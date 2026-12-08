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

// ---------------------------------------------------------------------------
// GE exchange endpoint rate limiter configuration.
//
// Constants are chosen for a pre-auth public endpoint that bridges a handful
// of Google Enterprise replicas to the Hub. Normal workload: a few exchanges
// per minute per bridge replica. The limiter defends against brute-force
// credential stuffing and outbound Google API amplification.
//
// Cache/exchange metrics (INFO-2) are NOT implemented here because #1620
// harness already records explicit per-replica cache hit/miss/exchange
// counters at the bridge layer, which is the correct observation point.
// ---------------------------------------------------------------------------

const (
	// geExchangeRatePerSecond is the sustained token refill rate per IP.
	// 10 requests/minute ≈ 0.167/s — generous enough for several bridge
	// replicas behind the same egress IP, tight enough to bound outbound
	// Google calls under abuse.
	geExchangeRatePerSecond = 10.0 / 60.0

	// geExchangeBurst is the maximum burst allowed per IP before the
	// sustained rate kicks in. Covers cold-start bursts from multiple
	// bridge replicas simultaneously initializing.
	geExchangeBurst = 20

	// geExchangeOverflowBurstMultiplier aliases the shared overflow burst
	// multiplier used by ipRateLimiter (kept for existing limiter tests).
	geExchangeOverflowBurstMultiplier = defaultIPRateLimiterOverflowBurstMultiplier //nolint:unused // referenced by ge_exchange_ratelimit_test.go

	// geExchangeMaxBodyBytes is the maximum request body size for the
	// exchange endpoint. Google ID tokens are typically 800-1200 bytes;
	// access tokens are ~170 bytes. The JSON envelope adds ~50 bytes.
	// 8 KB provides generous headroom without accepting unbounded bodies.
	geExchangeMaxBodyBytes = 8 * 1024
)

// geExchangeRateLimiter aliases ipRateLimiter for the GE exchange endpoint.
type geExchangeRateLimiter = ipRateLimiter

// newGEExchangeRateLimiter creates a per-IP rate limiter configured with the
// GE exchange endpoint's production defaults (10 req/min, burst 20).
func newGEExchangeRateLimiter() *geExchangeRateLimiter {
	return newIPRateLimiter(geExchangeRatePerSecond, geExchangeBurst)
}
