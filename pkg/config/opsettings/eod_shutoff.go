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

const maxAutoShutoffTimezoneLen = 64

// nonPortableAutoShutoffTimezones mirrors pkg/hub's nonPortableTimezoneNames so
// auto_shutoff_timezone enforces the same portable IANA zone rules as other
// Hub timezone settings.
var nonPortableAutoShutoffTimezones = map[string]bool{
	"Local":      true,
	"localtime":  true,
	"posixrules": true,
	"Factory":    true,
}

// ParseAutoShutoffTime strictly parses a 24-hour HH:MM string (00:00..23:59).
func ParseAutoShutoffTime(s string) (hour, minute int, err error) {
	if len(s) != 5 || s[2] != ':' {
		return 0, 0, fmt.Errorf("must be a valid 24-hour time in HH:MM format (00:00 to 23:59)")
	}
	for _, idx := range []int{0, 1, 3, 4} {
		if s[idx] < '0' || s[idx] > '9' {
			return 0, 0, fmt.Errorf("must be a valid 24-hour time in HH:MM format (00:00 to 23:59)")
		}
	}
	hour = int(s[0]-'0')*10 + int(s[1]-'0')
	minute = int(s[3]-'0')*10 + int(s[4]-'0')
	if hour > 23 || minute > 59 {
		return 0, 0, fmt.Errorf("must be a valid 24-hour time in HH:MM format (00:00 to 23:59)")
	}
	return hour, minute, nil
}

// ValidateAutoShutoffTimezone validates a non-empty portable IANA timezone name
// and returns the loaded *time.Location. Rejects empty values, leading/trailing
// whitespace, overly long names, non-portable tzdata names ("Local",
// "localtime", "posixrules", "Factory", "right/...", "posix/..."), and any name
// rejected by time.LoadLocation.
func ValidateAutoShutoffTimezone(tz string) (*time.Location, error) {
	if tz == "" {
		return nil, fmt.Errorf("time zone is required")
	}
	if len(tz) > maxAutoShutoffTimezoneLen {
		return nil, fmt.Errorf("time zone name must be at most %d characters", maxAutoShutoffTimezoneLen)
	}
	if strings.TrimSpace(tz) != tz {
		return nil, fmt.Errorf("time zone %q must not contain leading or trailing whitespace", tz)
	}
	if nonPortableAutoShutoffTimezones[tz] || strings.HasPrefix(tz, "right/") || strings.HasPrefix(tz, "posix/") {
		return nil, fmt.Errorf("time zone %q is not a portable IANA time zone name (e.g. America/Edmonton, UTC)", tz)
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("unknown IANA time zone %q: %w", tz, err)
	}
	return loc, nil
}

// NormalizeAutoShutoffExemptProjects trims whitespace, drops empty entries, and
// deduplicates project IDs while preserving order (case-sensitive).
func NormalizeAutoShutoffExemptProjects(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ValidateAutoShutoffDoc validates the end-of-day auto-shutoff fields of a
// lifecycle section JSON document.
//
// Like ValidateTelemetryTLS, this is deliberately invoked separately from
// Validate so Hub settings handlers can apply it only when a save touches any
// auto_shutoff_* key, keeping pre-existing invalid carried-forward state from
// blocking unrelated lifecycle saves.
func ValidateAutoShutoffDoc(doc json.RawMessage) []config.ValidationError {
	var lc LifecycleSettings
	if err := json.Unmarshal(doc, &lc); err != nil {
		return []config.ValidationError{{Message: "lifecycle: " + err.Error()}}
	}
	return lc.ValidateAutoShutoff()
}

// ValidateAutoShutoff validates the end-of-day auto-shutoff fields of a
// LifecycleSettings document. Returned paths are section-relative (e.g.
// "auto_shutoff_time") so callers can map them to koanf keys via
// sectionValidationEntries.
func (l LifecycleSettings) ValidateAutoShutoff() []config.ValidationError {
	var errs []config.ValidationError
	enabled := l.AutoShutoffEnabled != nil && *l.AutoShutoffEnabled

	if l.AutoShutoffTime != "" {
		if _, _, err := ParseAutoShutoffTime(l.AutoShutoffTime); err != nil {
			errs = append(errs, config.ValidationError{
				Path:    "auto_shutoff_time",
				Message: err.Error(),
			})
		}
	} else if enabled {
		errs = append(errs, config.ValidationError{
			Path:    "auto_shutoff_time",
			Message: "auto_shutoff_time is required when auto_shutoff_enabled is true",
		})
	}

	if l.AutoShutoffTimezone != "" {
		if _, err := ValidateAutoShutoffTimezone(l.AutoShutoffTimezone); err != nil {
			errs = append(errs, config.ValidationError{
				Path:    "auto_shutoff_timezone",
				Message: err.Error(),
			})
		}
	} else if enabled {
		errs = append(errs, config.ValidationError{
			Path:    "auto_shutoff_timezone",
			Message: "auto_shutoff_timezone is required when auto_shutoff_enabled is true",
		})
	}

	for i, id := range l.AutoShutoffExemptProjects {
		trimmed := strings.TrimSpace(id)
		path := fmt.Sprintf("auto_shutoff_exempt_projects.%d", i)
		if trimmed == "" {
			errs = append(errs, config.ValidationError{
				Path:    path,
				Message: "auto_shutoff_exempt_projects entries must not be empty or whitespace-only",
			})
			continue
		}
		if trimmed != id {
			errs = append(errs, config.ValidationError{
				Path:    path,
				Message: "auto_shutoff_exempt_projects entries must not contain leading or trailing whitespace",
			})
			continue
		}
		if containsASCIIControl(id) {
			errs = append(errs, config.ValidationError{
				Path:    path,
				Message: "auto_shutoff_exempt_projects entries must not contain control characters",
			})
		}
	}

	return errs
}

func containsASCIIControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
