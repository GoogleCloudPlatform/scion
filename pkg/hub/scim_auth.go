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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// scimAuthFailureRatePerSecond and scimAuthFailureBurst bound failed SCIM
	// authentication attempts per client IP (stricter than authenticated traffic
	// so brute-force floods cannot hit the token store or exhaust audit queues).
	scimAuthFailureRatePerSecond = 10.0 / 60.0
	scimAuthFailureBurst         = 10

	// scimTokenMaxBurst caps the instantaneous token-bucket burst when
	// rate_limit_per_minute is configured very high.
	scimTokenMaxBurst = 500

	// scimTokenTouchInterval throttles TouchSCIMTokenLastUsed writes per token
	// so steady IdP sync traffic does not amplify DB writes on every request.
	scimTokenTouchInterval = 60 * time.Second

	// scimTokenBucketMaxAge evicts idle per-token buckets during periodic cleanup.
	scimTokenBucketMaxAge = 15 * time.Minute
)

// isSCIMPath reports whether path targets the SCIM 2.0 protocol surface
// (/scim/v2 or /scim/v2/*).
func isSCIMPath(path string) bool {
	return strings.HasPrefix(path, "/scim/v2/") || path == "/scim/v2"
}

// writeSCIMShuttingDown writes an RFC 7644 503 response with Retry-After and
// Connection: close when a SCIM request arrives after shutdown has begun.
func writeSCIMShuttingDown(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(shutdownRetryAfterSeconds))
	w.Header().Set("Connection", "close")
	scim.WriteError(w, &scim.ProtocolError{
		Status: http.StatusServiceUnavailable,
		Detail: "the server is shutting down; retry shortly",
	})
}

// SCIMAuthConfig supplies UnifiedAuthMiddleware Step 0.5 with live access to
// SCIM feature gating, token store lookup, rate limiting, and audit emission.
type SCIMAuthConfig struct {
	// ExperimentEnabled reports whether hub.scim_provisioning is enabled.
	ExperimentEnabled func() bool
	// ConfigEnabled reports whether effectiveSCIMConfig().Enabled is true.
	ConfigEnabled func() bool
	// RateLimitPerMinute returns the current effective per-token RPM limit.
	RateLimitPerMinute func() int
	// TokenStore looks up SCIM tokens by SHA-256 hash and updates last_used.
	TokenStore store.SCIMTokenStore
	// Limiter enforces per-IP auth-failure and per-token request rate limits.
	Limiter *scimRateLimiter
	// EmitAudit emits scim/auth_failure audit envelopes through the reserved sink.
	EmitAudit func(ctx context.Context, input auditevent.SCIMEventInput)
	// ClientIP extracts the trusted client IP for audit and rate limiting.
	ClientIP func(r *http.Request) string
	// Now returns the clock for expiry and touch-throttling checks.
	Now func() time.Time
}

func (c *SCIMAuthConfig) nowUTC() time.Time {
	if c != nil && c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *SCIMAuthConfig) clientIP(r *http.Request) string {
	if c != nil && c.ClientIP != nil {
		return c.ClientIP(r)
	}
	return trustedClientIP(r, nil)
}

// newServerSCIMAuthConfig constructs the live SCIMAuthConfig wired into
// Server.authConfig during Server.New.
func newServerSCIMAuthConfig(s *Server, limiter *scimRateLimiter) *SCIMAuthConfig {
	return &SCIMAuthConfig{
		ExperimentEnabled: func() bool {
			return s.experimentEnabled(experiments.SCIMProvisioning)
		},
		ConfigEnabled: func() bool {
			return s.effectiveSCIMConfig().Enabled
		},
		RateLimitPerMinute: func() int {
			return s.effectiveSCIMConfig().RateLimitPerMinute
		},
		TokenStore: s.store,
		Limiter:    limiter,
		EmitAudit: func(ctx context.Context, input auditevent.SCIMEventInput) {
			s.emitSCIMAuditEvent(ctx, input)
		},
		ClientIP: s.clientIP,
		Now:      s.scimNow,
	}
}

type scimTokenBucket struct {
	tokens    float64
	lastCheck time.Time
}

// scimRateLimiter enforces two independent token-bucket budgets for /scim/v2/*:
//   - a strict per-client-IP bucket for authentication failures, and
//   - a per-token request bucket driven dynamically by SCIMRateLimitPerMinute.
//
// It also tracks per-token last-touch times in memory to throttle concurrent
// TouchSCIMTokenLastUsed writes.
type scimRateLimiter struct {
	authFail    *geExchangeRateLimiter
	trustedNets []*net.IPNet

	mu          sync.Mutex
	tokenBkt    map[string]*scimTokenBucket
	lastTouched map[string]time.Time
	nowFunc     func() time.Time
}

func newSCIMRateLimiter(trustedProxies []string, nowFn func() time.Time) *scimRateLimiter {
	failLim := newGEExchangeRateLimiter()
	failLim.rate = scimAuthFailureRatePerSecond
	failLim.burst = scimAuthFailureBurst
	if nowFn != nil {
		failLim.nowFunc = nowFn
	}
	return &scimRateLimiter{
		authFail:    failLim,
		trustedNets: parseTrustedProxies(trustedProxies),
		tokenBkt:    make(map[string]*scimTokenBucket),
		lastTouched: make(map[string]time.Time),
		nowFunc:     nowFn,
	}
}

func (l *scimRateLimiter) now() time.Time {
	if l != nil && l.nowFunc != nil {
		return l.nowFunc()
	}
	return time.Now()
}

// CheckAuthFailureBlocked reports whether clientIP has already exhausted its
// auth-failure bucket (or, when the per-IP table is saturated with active
// entries, the shared overflow bucket), without consuming a token (so valid
// requests from a clean IP never consume auth-failure budget, while
// brute-forcing IPs and spoofed-IP floods are rejected before touching the
// token database).
func (l *scimRateLimiter) CheckAuthFailureBlocked(clientIP string) (blocked bool, retryAfterSeconds int) {
	if l == nil || l.authFail == nil {
		return false, 0
	}
	key := rateLimitClientKey(clientIP)
	af := l.authFail
	af.mu.Lock()
	defer af.mu.Unlock()
	now := l.now()
	b, ok := af.buckets[key]
	if !ok {
		if af.maxEntries > 0 && len(af.buckets) < af.maxEntries {
			return false, 0
		}
		// Table is at capacity (or maxEntries <= 0): probe up to
		// geExchangeEvictProbes oldest entries read-only to check whether Allow
		// would evict one; if none qualify, check the shared overflow bucket.
		if af.maxEntries > 0 {
			cutoff := now.Add(-af.maxAge)
			elem := af.order.Back()
			for probes := 0; probes < geExchangeEvictProbes && elem != nil; probes++ {
				if ob, ok := elem.Value.(*geExchangeBucket); ok {
					if ob.lastCheck.Before(cutoff) || af.isRefilledLocked(ob, now) {
						return false, 0
					}
				}
				elem = elem.Prev()
			}
		}
		return checkOverflowBlockedLocked(af, now)
	}
	elapsed := now.Sub(b.lastCheck).Seconds()
	tokens := b.tokens
	if elapsed > 0 {
		tokens = math.Min(float64(af.burst), tokens+elapsed*af.rate)
	}
	if tokens >= 1.0 {
		return false, 0
	}
	if af.rate <= 0 {
		return true, 1
	}
	retry := int(math.Ceil((1.0 - tokens) / af.rate))
	if retry < 1 {
		retry = 1
	}
	return true, retry
}

// checkOverflowBlockedLocked evaluates the shared overflow bucket without
// consuming a token. Caller holds af.mu.
func checkOverflowBlockedLocked(af *geExchangeRateLimiter, now time.Time) (bool, int) {
	rate := af.overflowRate
	if rate <= 0 {
		rate = af.rate * geExchangeOverflowRateMultiplier
	}
	burst := af.overflowBurst
	if burst <= 0 {
		burst = af.burst * geExchangeOverflowBurstMultiplier
	}
	if burst < 1 {
		return true, 1
	}
	if !af.overflowInit {
		return false, 0
	}
	tokens := af.overflowTokens
	if elapsed := now.Sub(af.overflowLastCheck).Seconds(); elapsed > 0 {
		tokens = math.Min(float64(burst), tokens+elapsed*rate)
	}
	if tokens >= 1.0 {
		return false, 0
	}
	if rate <= 0 {
		return true, 1
	}
	retry := int(math.Ceil((1.0 - tokens) / rate))
	if retry < 1 {
		retry = 1
	}
	return true, retry
}

// AllowAuthFailure consumes one token from clientIP's auth-failure bucket.
// Returns allowed=false and retryAfterSeconds>=1 when the IP has exceeded its
// failure budget.
func (l *scimRateLimiter) AllowAuthFailure(clientIP string) (allowed bool, retryAfterSeconds int) {
	if l == nil || l.authFail == nil {
		return true, 0
	}
	return l.authFail.Allow(clientIP)
}

// AllowToken enforces the dynamic per-token requests-per-minute limit.
func (l *scimRateLimiter) AllowToken(tokenID string, rpm int) (allowed bool, retryAfterSeconds int) {
	if l == nil || tokenID == "" {
		return true, 0
	}
	if rpm <= 0 {
		rpm = opsettings.SCIMDefaultRateLimitPerMinute
	}
	rate := float64(rpm) / 60.0
	burst := rpm
	if burst > scimTokenMaxBurst {
		burst = scimTokenMaxBurst
	}
	if burst < 1 {
		burst = 1
	}

	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.tokenBkt[tokenID]
	if !ok {
		b = &scimTokenBucket{
			tokens:    float64(burst),
			lastCheck: now,
		}
		l.tokenBkt[tokenID] = b
	} else {
		elapsed := now.Sub(b.lastCheck).Seconds()
		if elapsed > 0 {
			b.tokens = math.Min(float64(burst), b.tokens+elapsed*rate)
			b.lastCheck = now
		} else if b.tokens > float64(burst) {
			b.tokens = float64(burst)
		}
	}

	if b.tokens < 1.0 {
		retry := int(math.Ceil((1.0 - b.tokens) / rate))
		if retry < 1 {
			retry = 1
		}
		return false, retry
	}
	b.tokens -= 1.0
	return true, 0
}

// ShouldTouchLastUsed returns true at most once per scimTokenTouchInterval for
// tokenID (considering both the stored LastUsed timestamp and in-memory touch
// deduplication).
func (l *scimRateLimiter) ShouldTouchLastUsed(tokenID string, stored *time.Time, now time.Time) bool {
	if stored != nil && now.Sub(*stored) < scimTokenTouchInterval {
		return false
	}
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if prev, ok := l.lastTouched[tokenID]; ok && now.Sub(prev) < scimTokenTouchInterval {
		return false
	}
	l.lastTouched[tokenID] = now
	return true
}

// StartCleanup runs background eviction for both the per-IP auth-failure
// limiter and the per-token bucket map until ctx is cancelled.
func (l *scimRateLimiter) StartCleanup(ctx context.Context) {
	if l == nil {
		return
	}
	if l.authFail != nil {
		l.authFail.StartCleanup(ctx)
	}
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cutoff := l.now().Add(-scimTokenBucketMaxAge)
				l.mu.Lock()
				for k, b := range l.tokenBkt {
					if b.lastCheck.Before(cutoff) {
						delete(l.tokenBkt, k)
					}
				}
				for k, ts := range l.lastTouched {
					if ts.Before(cutoff) {
						delete(l.lastTouched, k)
					}
				}
				l.mu.Unlock()
			}
		}
	}()
}

// serveSCIMAuth implements UnifiedAuthMiddleware Step 0.5 for every /scim/v2/*
// request. It NEVER falls through to any other auth arm: requests either pass
// with a verified scion_scim_* bearer token or receive an RFC 7644
// application/scim+json error response.
func serveSCIMAuth(w http.ResponseWriter, r *http.Request, next http.Handler, cfg AuthConfig, log *slog.Logger) {
	ctx := r.Context()
	scimCfg := cfg.SCIMAuth

	if scimCfg == nil || scimCfg.ExperimentEnabled == nil || !scimCfg.ExperimentEnabled() {
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusNotFound,
			Detail: "SCIM provisioning is not enabled",
		})
		return
	}

	clientIP := scimCfg.clientIP(r)
	if scimCfg.ConfigEnabled == nil || !scimCfg.ConfigEnabled() {
		if r.Header.Get("Authorization") != "" && scimCfg.EmitAudit != nil {
			allowAudit := true
			if scimCfg.Limiter != nil {
				allowAudit, _ = scimCfg.Limiter.AllowAuthFailure(clientIP)
			}
			if allowAudit {
				scimCfg.EmitAudit(ctx, auditevent.SCIMEventInput{
					Action:      auditevent.SCIMActionAuthFailure,
					FailureCode: auditevent.SCIMFailureDisabled,
					SourceIP:    clientIP,
				})
			}
		}
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusNotFound,
			Detail: "SCIM provisioning is not enabled",
		})
		return
	}

	emitFailure := func(code auditevent.SCIMFailureCode, tokenID string) {
		if scimCfg.EmitAudit != nil {
			scimCfg.EmitAudit(ctx, auditevent.SCIMEventInput{
				Action:      auditevent.SCIMActionAuthFailure,
				FailureCode: code,
				ResourceID:  tokenID,
				SourceIP:    clientIP,
			})
		}
	}

	rejectUnauthorized := func(code auditevent.SCIMFailureCode, tokenID, detail string) {
		if scimCfg.Limiter != nil {
			if allowed, retryAfter := scimCfg.Limiter.AllowAuthFailure(clientIP); !allowed {
				emitFailure(auditevent.SCIMFailureRateLimited, tokenID)
				w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
				scim.WriteError(w, &scim.ProtocolError{
					Status: http.StatusTooManyRequests,
					Detail: "too many SCIM authentication failures; retry later",
				})
				return
			}
		}
		emitFailure(code, tokenID)
		w.Header().Set("WWW-Authenticate", `Bearer realm="scim"`)
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusUnauthorized,
			Detail: detail,
		})
	}

	// Reject brute-forcing client IPs before touching the token store.
	if scimCfg.Limiter != nil {
		if blocked, retryAfter := scimCfg.Limiter.CheckAuthFailureBlocked(clientIP); blocked {
			emitFailure(auditevent.SCIMFailureRateLimited, "")
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			scim.WriteError(w, &scim.ProtocolError{
				Status: http.StatusTooManyRequests,
				Detail: "too many SCIM authentication failures; retry later",
			})
			return
		}
	}

	// Strict bearer extraction: ignore ProxyAuth headers, cookies, agent
	// headers, broker headers, and federation headers.
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if authHeader == "" {
		rejectUnauthorized(auditevent.SCIMFailureMissingCredentials, "", "SCIM bearer token is required")
		return
	}

	scheme, rawToken, hasSpace := strings.Cut(authHeader, " ")
	rawToken = strings.TrimSpace(rawToken)
	if !hasSpace || !strings.EqualFold(scheme, "Bearer") || rawToken == "" || strings.ContainsAny(rawToken, " \t\r\n") {
		rejectUnauthorized(auditevent.SCIMFailureMalformed, "", "malformed Authorization header; expected Bearer SCIM token")
		return
	}

	if !strings.HasPrefix(rawToken, store.SCIMTokenPrefix) {
		rejectUnauthorized(auditevent.SCIMFailureInvalidToken, "", "invalid SCIM bearer token")
		return
	}

	if scimCfg.TokenStore == nil {
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusServiceUnavailable,
			Detail: "SCIM token store unavailable",
		})
		return
	}

	sum := sha256.Sum256([]byte(rawToken))
	keyHash := hex.EncodeToString(sum[:])

	tok, err := scimCfg.TokenStore.GetSCIMTokenByHash(ctx, keyHash)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			rejectUnauthorized(auditevent.SCIMFailureInvalidToken, "", "invalid SCIM bearer token")
			return
		}
		if log != nil {
			log.ErrorContext(ctx, "SCIM token store lookup failed", "error", err)
		}
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusServiceUnavailable,
			Detail: "SCIM authentication temporarily unavailable",
		})
		return
	}

	if tok.Revoked {
		rejectUnauthorized(auditevent.SCIMFailureRevoked, tok.ID, "SCIM bearer token has been revoked")
		return
	}

	now := scimCfg.nowUTC()
	if tok.ExpiresAt != nil && !tok.ExpiresAt.After(now) {
		rejectUnauthorized(auditevent.SCIMFailureExpired, tok.ID, "SCIM bearer token has expired")
		return
	}

	// Enforce per-token request rate limit dynamically from effective config.
	if scimCfg.Limiter != nil {
		rpm := opsettings.SCIMDefaultRateLimitPerMinute
		if scimCfg.RateLimitPerMinute != nil {
			rpm = scimCfg.RateLimitPerMinute()
		}
		if allowed, retryAfter := scimCfg.Limiter.AllowToken(tok.ID, rpm); !allowed {
			emitFailure(auditevent.SCIMFailureRateLimited, tok.ID)
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			scim.WriteError(w, &scim.ProtocolError{
				Status: http.StatusTooManyRequests,
				Detail: "SCIM rate limit exceeded; retry later",
			})
			return
		}
	}

	// Best-effort throttled last_used update (at most once per 60s per token).
	if scimCfg.Limiter == nil || scimCfg.Limiter.ShouldTouchLastUsed(tok.ID, tok.LastUsed, now) {
		if touchErr := scimCfg.TokenStore.TouchSCIMTokenLastUsed(ctx, tok.ID, now); touchErr != nil && log != nil {
			log.DebugContext(ctx, "SCIM token last_used update failed", "token_id", tok.ID, "error", touchErr)
		}
	}

	ctx = authctx.WithSCIMToken(ctx, authctx.SCIMTokenInfo{
		ID:     tok.ID,
		Name:   tok.Name,
		Prefix: tok.Prefix,
	})
	ctx = contextWithCredentialContext(ctx, CredentialContext{
		Kind: CredentialKindSCIM,
		ID:   tok.ID,
		Type: "scim_token",
	})
	ctx = contextWithAuthType(ctx, AuthTypeSCIM)

	serveAfterAuth(w, next, r.WithContext(ctx))
}
