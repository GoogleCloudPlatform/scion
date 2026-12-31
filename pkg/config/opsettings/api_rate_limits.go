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
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
)

// ToConfig converts APIRateLimitsSettings into the value-typed
// config.HubAPIRateLimitsConfig (nil pointers become 0).
func (s APIRateLimitsSettings) ToConfig() config.HubAPIRateLimitsConfig {
	var out config.HubAPIRateLimitsConfig
	if s.HubRequestsPerMinute != nil {
		out.HubRequestsPerMinute = *s.HubRequestsPerMinute
	}
	if s.HubBurst != nil {
		out.HubBurst = *s.HubBurst
	}
	if s.DefaultProjectRequestsPerMinute != nil {
		out.DefaultProjectRequestsPerMinute = *s.DefaultProjectRequestsPerMinute
	}
	if s.DefaultProjectBurst != nil {
		out.DefaultProjectBurst = *s.DefaultProjectBurst
	}
	if s.MaxProjectRequestsPerMinute != nil {
		out.MaxProjectRequestsPerMinute = *s.MaxProjectRequestsPerMinute
	}
	return out
}

// Validate checks bounds and ceiling consistency for APIRateLimitsSettings.
func (s APIRateLimitsSettings) Validate() []config.ValidationError {
	var errs []config.ValidationError
	checkRange := func(path string, val *int, maxVal int) {
		if val == nil {
			return
		}
		if *val < 0 || *val > maxVal {
			errs = append(errs, config.ValidationError{
				Path:    path,
				Message: fmt.Sprintf("api_rate_limits.%s must be between 0 and %d, got %d", path, maxVal, *val),
			})
		}
	}
	checkRange("hub_requests_per_minute", s.HubRequestsPerMinute, config.HubAPIRateLimitsMaxRPM)
	checkRange("hub_burst", s.HubBurst, config.HubAPIRateLimitsMaxBurst)
	checkRange("default_project_requests_per_minute", s.DefaultProjectRequestsPerMinute, config.HubAPIRateLimitsMaxRPM)
	checkRange("default_project_burst", s.DefaultProjectBurst, config.HubAPIRateLimitsMaxBurst)
	checkRange("max_project_requests_per_minute", s.MaxProjectRequestsPerMinute, config.HubAPIRateLimitsMaxRPM)

	if s.MaxProjectRequestsPerMinute != nil && *s.MaxProjectRequestsPerMinute > 0 &&
		s.DefaultProjectRequestsPerMinute != nil && *s.DefaultProjectRequestsPerMinute > *s.MaxProjectRequestsPerMinute {
		errs = append(errs, config.ValidationError{
			Path: "default_project_requests_per_minute",
			Message: fmt.Sprintf(
				"api_rate_limits.default_project_requests_per_minute (%d) exceeds max_project_requests_per_minute ceiling (%d)",
				*s.DefaultProjectRequestsPerMinute, *s.MaxProjectRequestsPerMinute,
			),
		})
	}
	return errs
}

// ParseAPIRateLimitsDoc parses and validates a stored api_rate_limits document.
func ParseAPIRateLimitsDoc(raw json.RawMessage) (APIRateLimitsSettings, error) {
	if !json.Valid(raw) {
		return APIRateLimitsSettings{}, fmt.Errorf("api_rate_limits settings: invalid JSON")
	}
	var doc APIRateLimitsSettings
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return APIRateLimitsSettings{}, fmt.Errorf("api_rate_limits settings: %w", err)
	}
	if dec.More() {
		return APIRateLimitsSettings{}, fmt.Errorf("api_rate_limits settings: trailing data")
	}
	if errs := doc.Validate(); len(errs) > 0 {
		return APIRateLimitsSettings{}, fmt.Errorf("api_rate_limits settings: %s", errs[0].Message)
	}
	return doc, nil
}
