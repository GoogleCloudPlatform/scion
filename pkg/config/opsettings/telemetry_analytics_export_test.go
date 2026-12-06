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
	"testing"
	"time"
)

func TestValidate_TelemetryAnalyticsExport(t *testing.T) {
	tests := []struct {
		name    string
		doc     string
		wantErr bool
	}{
		{
			name: "valid full settings",
			doc:  `{"analytics_export":{"tick_interval":"10m","batch_size":2500,"lag_window":"3m"}}`,
		},
		{
			name: "valid empty object uses defaults",
			doc:  `{"analytics_export":{}}`,
		},
		{
			name: "minimum lag window 30s allowed",
			doc:  `{"analytics_export":{"lag_window":"30s"}}`,
		},
		{
			name:    "lag window below 30s floor rejected",
			doc:     `{"analytics_export":{"lag_window":"29s"}}`,
			wantErr: true,
		},
		{
			name:    "zero lag window rejected",
			doc:     `{"analytics_export":{"lag_window":"0s"}}`,
			wantErr: true,
		},
		{
			name:    "tick_interval below minimum rejected",
			doc:     `{"analytics_export":{"tick_interval":"30s"}}`,
			wantErr: true,
		},
		{
			name:    "tick_interval above maximum rejected",
			doc:     `{"analytics_export":{"tick_interval":"25h"}}`,
			wantErr: true,
		},
		{
			name:    "invalid tick_interval duration rejected",
			doc:     `{"analytics_export":{"tick_interval":"not-a-duration"}}`,
			wantErr: true,
		},
		{
			name:    "batch_size zero rejected",
			doc:     `{"analytics_export":{"batch_size":0}}`,
			wantErr: true,
		},
		{
			name:    "batch_size below 500 floor rejected",
			doc:     `{"analytics_export":{"batch_size":499}}`,
			wantErr: true,
		},
		{
			name: "batch_size at 500 minimum accepted",
			doc:  `{"analytics_export":{"batch_size":500}}`,
		},
		{
			name:    "batch_size above max rejected",
			doc:     `{"analytics_export":{"batch_size":50001}}`,
			wantErr: true,
		},
		{
			name:    "negative lag_window rejected",
			doc:     `{"analytics_export":{"lag_window":"-1m"}}`,
			wantErr: true,
		},
		{
			name:    "lag_window above max rejected",
			doc:     `{"analytics_export":{"lag_window":"2h"}}`,
			wantErr: true,
		},
		{
			name:    "unknown property rejected by schema",
			doc:     `{"analytics_export":{"unknown_key":true}}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schemaErrs := Validate("telemetry", json.RawMessage(tt.doc))
			valErrs := ValidateTelemetryAnalyticsExport(json.RawMessage(tt.doc))
			hasErr := len(schemaErrs) > 0 || len(valErrs) > 0
			if hasErr != tt.wantErr {
				t.Fatalf("hasErr=%v (schema=%v, val=%v), wantErr=%v", hasErr, schemaErrs, valErrs, tt.wantErr)
			}
		})
	}
}

func TestTelemetryAnalyticsExport_ResolveDefaults(t *testing.T) {
	var nilSettings *TelemetryAnalyticsExportSettings
	got := nilSettings.Resolve()
	if got.TickInterval != 5*time.Minute {
		t.Fatalf("default TickInterval = %s, want 5m", got.TickInterval)
	}
	if got.BatchSize != 5000 {
		t.Fatalf("default BatchSize = %d, want 5000", got.BatchSize)
	}
	if got.LagWindow != 2*time.Minute {
		t.Fatalf("default LagWindow = %s, want 2m", got.LagWindow)
	}

	bs := 1000
	custom := (&TelemetryAnalyticsExportSettings{
		TickInterval: "15m",
		BatchSize:    &bs,
		LagWindow:    "90s",
	}).Resolve()
	if custom.TickInterval != 15*time.Minute || custom.BatchSize != 1000 || custom.LagWindow != 90*time.Second {
		t.Fatalf("unexpected custom resolve: %+v", custom)
	}
}

func TestTelemetryAnalyticsExport_SeedExcludedKeys(t *testing.T) {
	for _, key := range []string{
		"telemetry.analytics_export",
		"telemetry.analytics_export.tick_interval",
		"telemetry.analytics_export.batch_size",
		"telemetry.analytics_export.lag_window",
	} {
		if !IsLayer1Key(key) {
			t.Fatalf("IsLayer1Key(%q) = false, want true", key)
		}
		if IsSeedableKey(key) {
			t.Fatalf("IsSeedableKey(%q) = true, want false", key)
		}
	}
}
