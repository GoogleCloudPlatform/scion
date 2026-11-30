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

package scmfetch

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// CooldownDefault is how long a credential scope is held back after a
	// rate-limit response that carries neither Retry-After nor a reset header.
	CooldownDefault = 60 * time.Second

	// CooldownMax caps how long a single rate-limit response can hold a
	// credential scope back, however far in the future the response says the
	// limit resets.
	CooldownMax = 5 * time.Minute

	// AnonScope is the cooldown and cache scope for unauthenticated requests.
	AnonScope = "anon"
)

// Cooldown records, per credential scope, a "not before" time set by an SCM
// rate-limit response, and holds requests for that scope back until then.
//
// Scopes are map keys only and are never logged or put into errors.
type Cooldown struct {
	now func() time.Time

	mu    sync.Mutex
	until map[string]time.Time
}

// NewCooldown returns an empty cooldown tracker. now may be nil, in which case
// time.Now is used.
func NewCooldown(now func() time.Time) *Cooldown {
	if now == nil {
		now = time.Now
	}
	return &Cooldown{now: now, until: make(map[string]time.Time)}
}

var sharedCooldown = NewCooldown(nil)

// SharedCooldown returns the process-wide cooldown tracker.
func SharedCooldown() *Cooldown { return sharedCooldown }

// Active reports whether scope is in a cooldown, and when it ends.
func (c *Cooldown) Active(scope string) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.until[scope]
	if !ok || !c.now().Before(t) {
		return time.Time{}, false
	}
	return t, true
}

// Now returns the cooldown tracker's current clock time.
func (c *Cooldown) Now() time.Time { return c.now() }

// Record starts or extends the cooldown for scope by d, returning the end time.
// A later response never shortens a cooldown already in place.
func (c *Cooldown) Record(scope string, d time.Duration) time.Time {
	return c.RecordUntil(scope, c.now().Add(capCooldown(d)))
}

// RecordUntil starts or extends the cooldown for scope until t, returning the
// effective end time. A later call never shortens a cooldown already in place.
func (c *Cooldown) RecordUntil(scope string, t time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for id, u := range c.until {
		if !now.Before(u) && id != scope {
			delete(c.until, id)
		}
	}
	if cur, ok := c.until[scope]; ok && cur.After(t) {
		return cur
	}
	c.until[scope] = t
	return t
}

// HasEntry reports whether scope currently has an entry in the cooldown map
// (even if already elapsed). Intended for tests verifying cleanup.
func (c *Cooldown) HasEntry(scope string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.until[scope]
	return ok
}

// ClearIfElapsed drops scope's entry once its cooldown has ended.
func (c *Cooldown) ClearIfElapsed(scope string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.until[scope]; ok && !c.now().Before(t) {
		delete(c.until, scope)
	}
}

// CooldownDuration derives the cooldown length from a rate-limit response's
// headers: Retry-After (seconds or HTTP date) first, then X-RateLimit-Reset
// or RateLimit-Reset (Unix seconds), else CooldownDefault; capped at CooldownMax.
func CooldownDuration(header http.Header, now time.Time) time.Duration {
	if header == nil {
		return CooldownDefault
	}
	if ra := strings.TrimSpace(header.Get("Retry-After")); ra != "" {
		if secs, ok := ParseRetryAfterSeconds(ra); ok && secs > 0 {
			return SecondsUpTo(secs, CooldownMax)
		}
		if t, err := http.ParseTime(ra); err == nil && t.After(now) {
			return capCooldown(t.Sub(now))
		}
	}
	for _, key := range []string{"X-RateLimit-Reset", "RateLimit-Reset"} {
		if rs := strings.TrimSpace(header.Get(key)); rs != "" {
			if unix, err := strconv.ParseInt(rs, 10, 64); err == nil {
				if t := time.Unix(unix, 0); t.After(now) {
					return capCooldown(t.Sub(now))
				}
			}
		}
	}
	return CooldownDefault
}

// ParseRetryAfterHeader parses a Retry-After header (non-negative integer
// seconds or HTTP date) relative to now.
func ParseRetryAfterHeader(header http.Header, now time.Time) (raw string, d time.Duration, ok bool) {
	if header == nil {
		return "", 0, false
	}
	raw = strings.TrimSpace(header.Get("Retry-After"))
	if raw == "" {
		return "", 0, false
	}
	if secs, valid := ParseRetryAfterSeconds(raw); valid && secs >= 0 {
		return raw, SecondsUpTo(secs, time.Duration(math.MaxInt64)), true
	}
	if t, err := http.ParseTime(raw); err == nil {
		if !t.After(now) {
			return raw, 0, true
		}
		return raw, t.Sub(now), true
	}
	return raw, 0, false
}

// ParseRetryAfterSeconds parses a Retry-After value given in seconds.
func ParseRetryAfterSeconds(v string) (int64, bool) {
	secs, err := strconv.ParseInt(v, 10, 64)
	if err == nil {
		return secs, true
	}
	if errors.Is(err, strconv.ErrRange) && v != "" && strings.Trim(v, "0123456789") == "" {
		return math.MaxInt64, true
	}
	return 0, false
}

// SecondsUpTo converts a non-negative count of seconds to a duration capped at max.
func SecondsUpTo(secs int64, max time.Duration) time.Duration {
	if secs <= 0 {
		return 0
	}
	if secs >= int64(max/time.Second) {
		return max
	}
	return time.Duration(secs) * time.Second
}

func capCooldown(d time.Duration) time.Duration {
	if d <= 0 {
		return CooldownDefault
	}
	if d > CooldownMax {
		return CooldownMax
	}
	return d
}
