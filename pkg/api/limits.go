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

package api

import (
	"fmt"
	"strconv"
	"time"
)

// Duration backstop constants (ptone/scion#9372).
const (
	// LabelRunDeadline is the container label (Docker/Podman/Apple/Cloud Run
	// Sandbox) or resource annotation (Kubernetes/Cloud Run Instances) storing
	// an agent run's absolute UTC RFC3339 deadline for the broker backstop.
	LabelRunDeadline = "scion.dev/run-deadline"

	// DurationBackstopGrace is the cooperative shutdown grace added on top of
	// effective max_duration, matching limitsExceededStopGrace so sciontool's
	// clean exit-10 path normally wins before the broker hard stop fires.
	DurationBackstopGrace = 2 * time.Minute

	// DurationBackstopStartupAllowance covers image pull, container/pod/instance
	// creation, in-container git clone, and pre-start hooks that execute before
	// sciontool arms its own max_duration timer, so slow startups do not cause
	// the broker backstop (or Kubernetes activeDeadlineSeconds) to fire ahead
	// of sciontool.
	DurationBackstopStartupAllowance = 10 * time.Minute

	// DurationBackstopTotalGrace is the total grace added to effective
	// max_duration (2m cooperative grace + 10m startup allowance = 12m) when
	// stamping scion.dev/run-deadline and Kubernetes spec.activeDeadlineSeconds.
	DurationBackstopTotalGrace = DurationBackstopGrace + DurationBackstopStartupAllowance

	// ReasonMaxDurationBackstop is the status message / reason reported when
	// the broker backstop (or Kubernetes activeDeadlineSeconds) terminates an
	// expired run.
	ReasonMaxDurationBackstop = "max_duration_backstop"
)

// Count limits (ScionConfig.MaxTurns and MaxModelCalls) are optional typed
// values with three states (ptone/scion#5605):
//
//   - nil: not set. The agent inherits the limit from its template chain,
//     else from the hub and broker default limits.
//   - 0: no limit. It is an explicit value: it overrides an inherited
//     limit, and the default limits never fill it.
//   - n >= 1: a limit of n.
//
// On the wire and in YAML, an absent key or null is nil and 0 is "no
// limit". max_duration keeps its string form, which already has the same
// three states: "" (inherit), "0" (no limit) and a duration.

// IntPtr returns a pointer to a copy of n.
func IntPtr(n int) *int { return &n }

// CloneIntPtr returns a pointer to a copy of *p, or nil for nil, so a merged
// config never aliases a caller's value.
func CloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// IntPtrEqual reports whether a and b are both nil, or both non-nil with the
// same value.
func IntPtrEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// CountLimit reports the effective count limit p sets: limited is true and n
// the limit when p is a positive value; nil (unset) and 0 (no limit) both
// give no limit. It is what the launch path enforces, after the default
// limits have filled a nil value.
func CountLimit(p *int) (n int, limited bool) {
	if p == nil || *p <= 0 {
		return 0, false
	}
	return *p, true
}

// IsUnlimitedCount reports whether p is an explicit "no limit" (0).
func IsUnlimitedCount(p *int) bool { return p != nil && *p == 0 }

// ValidateCountLimit rejects a negative count limit. nil, 0 (no limit) and
// positive values are valid.
func ValidateCountLimit(key string, p *int) error {
	if p != nil && *p < 0 {
		return fmt.Errorf("%s must be 0 (no limit) or a positive number, got %d", key, *p)
	}
	return nil
}

// ValidateDurationLimit rejects a duration string that fails ParseDuration
// (negative, whitespace-padded, whitespace-only, or malformed). Empty ""
// (inherit/unset), "0"/"0s" (explicit no limit), and positive Go durations
// are valid.
func ValidateDurationLimit(key, s string) error {
	if _, err := ParseDuration(s); err != nil {
		return fmt.Errorf("%s must be a non-negative duration (e.g., \"30m\", \"2h\", or \"0\" for no limit): %w", key, err)
	}
	return nil
}

// TurnLimit returns the effective turn limit of c (see CountLimit).
func (c *ScionConfig) TurnLimit() (n int, limited bool) {
	if c == nil {
		return 0, false
	}
	return CountLimit(c.MaxTurns)
}

// ModelCallLimit returns the effective model-call limit of c (see
// CountLimit).
func (c *ScionConfig) ModelCallLimit() (n int, limited bool) {
	if c == nil {
		return 0, false
	}
	return CountLimit(c.MaxModelCalls)
}

// FormatCountLimit renders an optional count limit for messages and logs:
// "unset" for nil, "0" for no limit, else the number.
func FormatCountLimit(p *int) string {
	if p == nil {
		return "unset"
	}
	return strconv.Itoa(*p)
}

// LimitCeilings carries Hub-operator upper bounds on agent run limits.
// A zero count or empty duration means no ceiling for that field.
// When a ceiling is set (> 0), effective limits are clamped into [1, ceiling]:
// explicit 0 / "0" (unlimited) and unset values are clamped/filled to the
// ceiling.
type LimitCeilings struct {
	MaxTurns      int    `json:"maxTurns,omitempty"`
	MaxModelCalls int    `json:"maxModelCalls,omitempty"`
	MaxDuration   string `json:"maxDuration,omitempty"`
}

// IsEmpty reports whether no ceiling is set. Safe on a nil receiver.
func (c *LimitCeilings) IsEmpty() bool {
	if c == nil {
		return true
	}
	return c.MaxTurns <= 0 && c.MaxModelCalls <= 0 && c.MaxDuration == ""
}

// Clone returns a copy of c, or nil when c is nil.
func (c *LimitCeilings) Clone() *LimitCeilings {
	if c == nil {
		return nil
	}
	cp := *c
	return &cp
}
