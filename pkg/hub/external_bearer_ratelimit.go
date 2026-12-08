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
// External-bearer rate limiter — per-client-IP token bucket
// guarding the external-bearer authentication path (auth_external_bearer.go).
//
// Without it, any unauthenticated client could make the Hub call out to
// Google (the access-token verification round trip, or forced JWKS refreshes)
// for every random opaque string it sends as a bearer token. authenticateExternalBearer
// consults this limiter only on a Google-credential-cache MISS (a cache hit
// is already free of any upstream call, so it does not need — and must not
// be subject to — this budget).
//
// Configured on top of requestIPRateLimiter (ip_ratelimit.go) and
// trustedClientIP (client_ip.go).
// ---------------------------------------------------------------------------

const (
	// externalBearerRatePerSecond is the sustained per-IP request budget for
	// external-bearer authentication attempts that miss the credential cache.
	externalBearerRatePerSecond = 5.0
	// externalBearerBurst is the maximum per-IP burst before the sustained
	// rate applies.
	externalBearerBurst = 20
)

// externalBearerRateLimiter is a per-client-IP token bucket rate limiter for
// the external-bearer authentication path.
type externalBearerRateLimiter = requestIPRateLimiter

// newExternalBearerRateLimiter creates a rate limiter with the default
// budget (5 rps / burst 20 per IP). trustedProxies is parsed once at
// construction: trusted-proxy configuration is a startup-time setting,
// not part of the request-time hot-reload surface (that is
// FederationAuth's atomic.Pointer, which googleTrust reads fresh on every
// call — see auth_external_bearer.go).
func newExternalBearerRateLimiter(trustedProxies []string) *externalBearerRateLimiter {
	return newRequestIPRateLimiter(externalBearerRatePerSecond, externalBearerBurst, trustedProxies)
}
