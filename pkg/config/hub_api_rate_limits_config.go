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

import "fmt"

// API rate-limit koanf keys and validation bounds (settings server.hub.api_rate_limits,
// ptone/scion#302, ptone/scion#13348).
const (
	// HubAPIRateLimitsHubRequestsPerMinuteKey is the koanf path of
	// server.hub.api_rate_limits.hub_requests_per_minute.
	HubAPIRateLimitsHubRequestsPerMinuteKey = "server.hub.api_rate_limits.hub_requests_per_minute"
	// HubAPIRateLimitsHubBurstKey is the koanf path of
	// server.hub.api_rate_limits.hub_burst.
	HubAPIRateLimitsHubBurstKey = "server.hub.api_rate_limits.hub_burst"
	// HubAPIRateLimitsDefaultProjectRequestsPerMinuteKey is the koanf path of
	// server.hub.api_rate_limits.default_project_requests_per_minute.
	HubAPIRateLimitsDefaultProjectRequestsPerMinuteKey = "server.hub.api_rate_limits.default_project_requests_per_minute"
	// HubAPIRateLimitsDefaultProjectBurstKey is the koanf path of
	// server.hub.api_rate_limits.default_project_burst.
	HubAPIRateLimitsDefaultProjectBurstKey = "server.hub.api_rate_limits.default_project_burst"
	// HubAPIRateLimitsMaxProjectRequestsPerMinuteKey is the koanf path of
	// server.hub.api_rate_limits.max_project_requests_per_minute.
	HubAPIRateLimitsMaxProjectRequestsPerMinuteKey = "server.hub.api_rate_limits.max_project_requests_per_minute"

	// HubAPIRateLimitsMaxRPM is the upper bound for requests-per-minute fields.
	HubAPIRateLimitsMaxRPM = 1_000_000
	// HubAPIRateLimitsMaxBurst is the upper bound for burst fields.
	HubAPIRateLimitsMaxBurst = 5_000_000
)

// HubAPIRateLimitsConfig holds Hub-wide and default per-project HTTP API rate
// limits (settings server.hub.api_rate_limits). Zero means unlimited (or
// default burst equal to the effective requests-per-minute value).
type HubAPIRateLimitsConfig struct {
	HubRequestsPerMinute            int `json:"hub_requests_per_minute,omitempty" yaml:"hub_requests_per_minute,omitempty" koanf:"hub_requests_per_minute"`
	HubBurst                        int `json:"hub_burst,omitempty" yaml:"hub_burst,omitempty" koanf:"hub_burst"`
	DefaultProjectRequestsPerMinute int `json:"default_project_requests_per_minute,omitempty" yaml:"default_project_requests_per_minute,omitempty" koanf:"default_project_requests_per_minute"`
	DefaultProjectBurst             int `json:"default_project_burst,omitempty" yaml:"default_project_burst,omitempty" koanf:"default_project_burst"`
	MaxProjectRequestsPerMinute     int `json:"max_project_requests_per_minute,omitempty" yaml:"max_project_requests_per_minute,omitempty" koanf:"max_project_requests_per_minute"`
}

// IsZero reports whether all API rate-limit fields are unset (0).
func (c HubAPIRateLimitsConfig) IsZero() bool {
	return c == (HubAPIRateLimitsConfig{})
}

// Validate checks bounds and ceiling consistency for HubAPIRateLimitsConfig.
func (c HubAPIRateLimitsConfig) Validate() error {
	rpmFields := []struct {
		key string
		v   int
	}{
		{"hub_requests_per_minute", c.HubRequestsPerMinute},
		{"default_project_requests_per_minute", c.DefaultProjectRequestsPerMinute},
		{"max_project_requests_per_minute", c.MaxProjectRequestsPerMinute},
	}
	for _, f := range rpmFields {
		if f.v < 0 || f.v > HubAPIRateLimitsMaxRPM {
			return fmt.Errorf("invalid server.hub.api_rate_limits.%s %d: must be between 0 and %d", f.key, f.v, HubAPIRateLimitsMaxRPM)
		}
	}
	burstFields := []struct {
		key string
		v   int
	}{
		{"hub_burst", c.HubBurst},
		{"default_project_burst", c.DefaultProjectBurst},
	}
	for _, f := range burstFields {
		if f.v < 0 || f.v > HubAPIRateLimitsMaxBurst {
			return fmt.Errorf("invalid server.hub.api_rate_limits.%s %d: must be between 0 and %d", f.key, f.v, HubAPIRateLimitsMaxBurst)
		}
	}
	if c.MaxProjectRequestsPerMinute > 0 && c.DefaultProjectRequestsPerMinute > c.MaxProjectRequestsPerMinute {
		return fmt.Errorf("invalid server.hub.api_rate_limits.default_project_requests_per_minute (%d): must not exceed max_project_requests_per_minute (%d)",
			c.DefaultProjectRequestsPerMinute, c.MaxProjectRequestsPerMinute)
	}
	return nil
}
