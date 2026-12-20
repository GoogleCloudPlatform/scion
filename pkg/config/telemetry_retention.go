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

package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// Default and minimum Hub DB usage-ledger retention windows (Tokenomics §4.2).
// Explicit 0 means opt-in unlimited retention for any *_days field.
const (
	DefaultRetentionUsageEventsDays           = 45
	DefaultRetentionUsageEventsDaysWithExport = 7
	MinRetentionUsageEventsDays               = 7
	MinRetentionUsageEventsDaysWithoutExport  = 35
	DefaultRetentionHourlyRollupsDays         = 14
	MinRetentionHourlyRollupsDays             = 1
	DefaultRetentionDailyRollupsDays          = 365
	MinRetentionDailyRollupsDays              = 90
	DefaultRetentionScopeCountersDays         = 90
	MinRetentionScopeCountersDays             = 65
	DefaultRetentionGroupRollupsDays          = 365
	MinRetentionGroupRollupsDays              = 90
	DefaultRetentionBudgetStateDays           = 90
	MinRetentionBudgetStateDays               = 1
	DefaultRetentionMeterHealthDays           = 30
	MinRetentionMeterHealthDays               = 1
	MinRetentionRunAttributionDays            = 365

	DefaultRetentionSweepInterval = 24 * time.Hour
	MinRetentionSweepInterval     = time.Minute
	DefaultRetentionBatchSize     = 5000
	MinRetentionBatchSize         = 1
	MaxRetentionBatchSize         = 50000
)

// ResolvedTelemetryRetention holds validated, defaulted Hub DB retention
// parameters ready for the retention sweeper and usage read paths.
// A 0 value on any *_Days field means unlimited retention (no deletion).
type ResolvedTelemetryRetention struct {
	UsageEventsDays    int
	HourlyRollupsDays  int
	DailyRollupsDays   int
	ScopeCountersDays  int
	GroupRollupsDays   int
	BudgetStateDays    int
	MeterHealthDays    int
	RunAttributionDays int // derived: 0 if DailyRollupsDays == 0, else max(365, DailyRollupsDays)
	SweepInterval      time.Duration
	BatchSize          int
}

// DefaultResolvedTelemetryRetention returns the compiled default retention settings.
func DefaultResolvedTelemetryRetention() ResolvedTelemetryRetention {
	return ResolvedTelemetryRetention{
		UsageEventsDays:    DefaultRetentionUsageEventsDays,
		HourlyRollupsDays:  DefaultRetentionHourlyRollupsDays,
		DailyRollupsDays:   DefaultRetentionDailyRollupsDays,
		ScopeCountersDays:  DefaultRetentionScopeCountersDays,
		GroupRollupsDays:   DefaultRetentionGroupRollupsDays,
		BudgetStateDays:    DefaultRetentionBudgetStateDays,
		MeterHealthDays:    DefaultRetentionMeterHealthDays,
		RunAttributionDays: MinRetentionRunAttributionDays,
		SweepInterval:      DefaultRetentionSweepInterval,
		BatchSize:          DefaultRetentionBatchSize,
	}
}

// TelemetryRetentionResolveOptions controls runtime context that affects
// usage_events retention defaults and floors.
type TelemetryRetentionResolveOptions struct {
	// AnalyticsExportEnabled reports whether GCS analytics export
	// (tokenomics.analytics_export) is enabled. Short (< 35d) usage_events
	// retention and the 7d default are gated exclusively on GCS export;
	// Cloud Logging forwarding alone is not sufficient.
	AnalyticsExportEnabled bool
}

// ResolveTelemetryRetention applies defaults to cfg (which may be nil) and
// derives RunAttributionDays assuming GCS analytics export is not enabled
// (default 45d, floor 35d). Values below minimum (other than 0 = unlimited)
// are clamped to their minimums defensively; callers validating user input
// should call ValidateTelemetryRetention first.
func ResolveTelemetryRetention(cfg *api.TelemetryRetentionConfig) ResolvedTelemetryRetention {
	return ResolveTelemetryRetentionWithOptions(cfg, TelemetryRetentionResolveOptions{})
}

// ResolveTelemetryRetentionWithOptions applies defaults and floors to cfg
// (which may be nil) according to opts. When opts.AnalyticsExportEnabled is
// true, usage_events_days defaults to 7 and allows values down to 7 (preserving
// explicit operator overrides including 0 = unlimited). When false,
// usage_events_days defaults to 45 and clamps non-zero values below 35 up to 35.
func ResolveTelemetryRetentionWithOptions(cfg *api.TelemetryRetentionConfig, opts TelemetryRetentionResolveOptions) ResolvedTelemetryRetention {
	usageEventsDefault := DefaultRetentionUsageEventsDays
	usageEventsMin := MinRetentionUsageEventsDaysWithoutExport
	if opts.AnalyticsExportEnabled {
		usageEventsDefault = DefaultRetentionUsageEventsDaysWithExport
		usageEventsMin = MinRetentionUsageEventsDays
	}

	out := DefaultResolvedTelemetryRetention()
	out.UsageEventsDays = usageEventsDefault
	if cfg == nil {
		return out
	}
	out.UsageEventsDays = resolveRetentionDays(cfg.UsageEventsDays, usageEventsDefault, usageEventsMin)
	out.HourlyRollupsDays = resolveRetentionDays(cfg.HourlyRollupsDays, DefaultRetentionHourlyRollupsDays, MinRetentionHourlyRollupsDays)
	out.DailyRollupsDays = resolveRetentionDays(cfg.DailyRollupsDays, DefaultRetentionDailyRollupsDays, MinRetentionDailyRollupsDays)
	out.ScopeCountersDays = resolveRetentionDays(cfg.ScopeCountersDays, DefaultRetentionScopeCountersDays, MinRetentionScopeCountersDays)
	out.GroupRollupsDays = resolveRetentionDays(cfg.GroupRollupsDays, DefaultRetentionGroupRollupsDays, MinRetentionGroupRollupsDays)
	out.BudgetStateDays = resolveRetentionDays(cfg.BudgetStateDays, DefaultRetentionBudgetStateDays, MinRetentionBudgetStateDays)
	out.MeterHealthDays = resolveRetentionDays(cfg.MeterHealthDays, DefaultRetentionMeterHealthDays, MinRetentionMeterHealthDays)

	if out.DailyRollupsDays == 0 {
		out.RunAttributionDays = 0
	} else {
		out.RunAttributionDays = max(MinRetentionRunAttributionDays, out.DailyRollupsDays)
	}

	if s := strings.TrimSpace(cfg.SweepInterval); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d >= MinRetentionSweepInterval {
			out.SweepInterval = d
		}
	}
	if cfg.BatchSize != nil {
		bs := *cfg.BatchSize
		if bs < MinRetentionBatchSize {
			bs = DefaultRetentionBatchSize
		} else if bs > MaxRetentionBatchSize {
			bs = MaxRetentionBatchSize
		}
		out.BatchSize = bs
	}
	return out
}

func resolveRetentionDays(ptr *int, def, minVal int) int {
	if ptr == nil {
		return def
	}
	v := *ptr
	if v == 0 {
		return 0
	}
	if v < minVal {
		return minVal
	}
	return v
}

// ValidateTelemetryRetention validates telemetry.retention.* values, rejecting
// negative values, non-zero values below each table's minimum, invalid sweep
// intervals, and out-of-range batch sizes. Explicit 0 on *_days fields is valid
// (opt-in unlimited retention). Allows usage_events_days down to
// MinRetentionUsageEventsDays (7); runtime resolution and admin settings saves
// enforce the >= 35d floor when tokenomics.analytics_export is disabled.
func ValidateTelemetryRetention(cfg *api.TelemetryRetentionConfig) error {
	return ValidateTelemetryRetentionWithExport(cfg, true)
}

// ValidateTelemetryRetentionWithExport validates telemetry.retention.* values
// taking into account whether GCS analytics export (tokenomics.analytics_export)
// is enabled. When analyticsExportEnabled is false, non-zero usage_events_days
// below MinRetentionUsageEventsDaysWithoutExport (35) are rejected.
func ValidateTelemetryRetentionWithExport(cfg *api.TelemetryRetentionConfig, analyticsExportEnabled bool) error {
	if cfg == nil {
		return nil
	}
	if analyticsExportEnabled {
		if err := validateRetentionDaysField("usage_events_days", cfg.UsageEventsDays, MinRetentionUsageEventsDays); err != nil {
			return err
		}
	} else if cfg.UsageEventsDays != nil {
		v := *cfg.UsageEventsDays
		if v < 0 {
			return fmt.Errorf("telemetry.retention.usage_events_days: must be 0 (unlimited) or >= %d, got %d",
				MinRetentionUsageEventsDaysWithoutExport, v)
		}
		if v > 0 && v < MinRetentionUsageEventsDaysWithoutExport {
			return fmt.Errorf("telemetry.retention.usage_events_days: values below %d require tokenomics.analytics_export (GCS export) to be enabled, got %d",
				MinRetentionUsageEventsDaysWithoutExport, v)
		}
	}
	if err := validateRetentionDaysField("hourly_rollups_days", cfg.HourlyRollupsDays, MinRetentionHourlyRollupsDays); err != nil {
		return err
	}
	if err := validateRetentionDaysField("daily_rollups_days", cfg.DailyRollupsDays, MinRetentionDailyRollupsDays); err != nil {
		return err
	}
	if err := validateRetentionDaysField("scope_counters_days", cfg.ScopeCountersDays, MinRetentionScopeCountersDays); err != nil {
		return err
	}
	if err := validateRetentionDaysField("group_rollups_days", cfg.GroupRollupsDays, MinRetentionGroupRollupsDays); err != nil {
		return err
	}
	if err := validateRetentionDaysField("budget_state_days", cfg.BudgetStateDays, MinRetentionBudgetStateDays); err != nil {
		return err
	}
	if err := validateRetentionDaysField("meter_health_days", cfg.MeterHealthDays, MinRetentionMeterHealthDays); err != nil {
		return err
	}
	if s := strings.TrimSpace(cfg.SweepInterval); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("telemetry.retention.sweep_interval: invalid duration %q: %w", cfg.SweepInterval, err)
		}
		if d < MinRetentionSweepInterval {
			return fmt.Errorf("telemetry.retention.sweep_interval: must be at least %s, got %s", MinRetentionSweepInterval, d)
		}
	}
	if cfg.BatchSize != nil {
		bs := *cfg.BatchSize
		if bs < MinRetentionBatchSize || bs > MaxRetentionBatchSize {
			return fmt.Errorf("telemetry.retention.batch_size: must be between %d and %d, got %d",
				MinRetentionBatchSize, MaxRetentionBatchSize, bs)
		}
	}
	return nil
}

func validateRetentionDaysField(name string, ptr *int, minVal int) error {
	if ptr == nil {
		return nil
	}
	v := *ptr
	if v < 0 {
		return fmt.Errorf("telemetry.retention.%s: must be 0 (unlimited) or >= %d, got %d", name, minVal, v)
	}
	if v > 0 && v < minVal {
		return fmt.Errorf("telemetry.retention.%s: must be 0 (unlimited) or >= %d, got %d", name, minVal, v)
	}
	return nil
}

// ValidateV1TelemetryRetention applies ValidateTelemetryRetention to a
// settings-file (or hub telemetry section) V1TelemetryRetentionConfig.
func ValidateV1TelemetryRetention(cfg *V1TelemetryRetentionConfig) error {
	return ValidateV1TelemetryRetentionWithExport(cfg, true)
}

// ValidateV1TelemetryRetentionWithExport applies
// ValidateTelemetryRetentionWithExport to a V1TelemetryRetentionConfig.
func ValidateV1TelemetryRetentionWithExport(cfg *V1TelemetryRetentionConfig, analyticsExportEnabled bool) error {
	if cfg == nil {
		return nil
	}
	return ValidateTelemetryRetentionWithExport(&api.TelemetryRetentionConfig{
		UsageEventsDays:   cfg.UsageEventsDays,
		HourlyRollupsDays: cfg.HourlyRollupsDays,
		DailyRollupsDays:  cfg.DailyRollupsDays,
		ScopeCountersDays: cfg.ScopeCountersDays,
		GroupRollupsDays:  cfg.GroupRollupsDays,
		BudgetStateDays:   cfg.BudgetStateDays,
		MeterHealthDays:   cfg.MeterHealthDays,
		SweepInterval:     cfg.SweepInterval,
		BatchSize:         cfg.BatchSize,
	}, analyticsExportEnabled)
}
