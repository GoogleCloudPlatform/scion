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

package githubfetch

import (
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

const (
	// CooldownDefault is how long a credential scope is held back after a
	// rate-limit response that carries neither Retry-After nor
	// X-RateLimit-Reset.
	CooldownDefault = scmfetch.CooldownDefault

	// CooldownMax caps how long a single rate-limit response can hold a
	// credential scope back, however far in the future the response says the
	// limit resets.
	CooldownMax = scmfetch.CooldownMax

	// AnonScope is the cooldown and cache scope for unauthenticated requests.
	AnonScope = scmfetch.AnonScope

	secondaryLimitPeek = 4096
)

// Cooldown records, per credential scope, a "not before" time set by a GitHub
// rate-limit response, and holds requests for that scope back until then.
type Cooldown = scmfetch.Cooldown

// NewCooldown returns an empty cooldown tracker. now may be nil, in which case
// time.Now is used.
func NewCooldown(now func() time.Time) *Cooldown {
	return scmfetch.NewCooldown(now)
}

// SharedCooldown returns the process-wide cooldown tracker.
func SharedCooldown() *Cooldown { return scmfetch.SharedCooldown() }

// IsRateLimitStatus reports whether a response status, headers, and optional
// body snippet represent a GitHub rate-limit response (429, 403 with
// X-RateLimit-Remaining: 0, or 403 with "secondary rate limit" in body).
func IsRateLimitStatus(status int, header http.Header, body []byte) bool {
	switch status {
	case http.StatusTooManyRequests:
		return true
	case http.StatusForbidden:
		if header != nil && header.Get("X-RateLimit-Remaining") == "0" {
			return true
		}
		if len(body) > 0 && strings.Contains(strings.ToLower(string(body)), "secondary rate limit") {
			return true
		}
	}
	return false
}

// CooldownDuration derives the cooldown length from a rate-limit response's
// headers: Retry-After (seconds or HTTP date) first, then X-RateLimit-Reset
// (Unix seconds), else CooldownDefault; capped at CooldownMax.
func CooldownDuration(header http.Header, now time.Time) time.Duration {
	return scmfetch.CooldownDuration(header, now)
}

// ParseRetryAfterSeconds parses a Retry-After value given in seconds.
func ParseRetryAfterSeconds(v string) (int64, bool) {
	return scmfetch.ParseRetryAfterSeconds(v)
}

// SecondsUpTo converts a non-negative count of seconds to a duration capped at max.
func SecondsUpTo(secs int64, max time.Duration) time.Duration {
	return scmfetch.SecondsUpTo(secs, max)
}
