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

// devLocalAuthorityEnabled reports whether THIS server currently accepts
// the recognized local dev user as an authority source at all (B.3 R6,
// ptone/scion#2342): dev-token authentication is enabled and the well-known
// DevUserID row has been seeded.
//
// Both of those are gated by the single ServerConfig.DevAuthToken != ""
// condition, so that one bit is exactly what this reports:
//   - New's "Build unified auth configuration" block sets
//     AuthConfig.DevAuthEnabled from cfg.DevAuthToken != "", and
//     srv.authConfig (assigned exactly once, in New) is the only AuthConfig
//     UnifiedAuthMiddleware is ever called with. UnifiedAuthMiddleware's
//     tokenTypeDev arm checks DevAuthEnabled before accepting a dev token,
//     and the tokenTypeUser fallback's dev-token arm checks the same field.
//   - New seeds the DevUserID row (seedDevUser) only when cfg.DevAuthToken
//     != "", so a server with dev-auth off never seeds it during that
//     startup (a row seeded some other way, e.g. directly in a test, does
//     not change this bit — see setDevLocalAuthorityEnabled).
//
// A nil receiver (a zero-value or never-constructed AuthzService) reports
// false: fail closed.
//
// Invariant: for any single running server, isTrustedLocalDevUser(id) ==
// true implies devLocalAuthorityEnabled() == true — the concrete *DevUser
// this server's request pipeline can produce only ever comes from
// NewDevUser, itself only reachable through the same dev-token code paths
// this bit tracks. This method does not change isTrustedLocalDevUser's
// semantics, and it does not change E.2b's attribution (initiatorCredentialKindFor
// still requires the identity assertion regardless of this flag); it exists
// so B.3's fire-time authority decision can additionally confirm this
// server currently admits dev_local at all before trusting a previously
// stored dev_local row (a server later reconfigured with dev-auth off must
// not honor an old dev_local row's authority). Enforced, on both sides of
// dev-auth on/off and through the real UnifiedAuthMiddleware wiring (not a
// re-derivation of cfg.DevAuthToken != ""), by
// TestAuthzService_DevLocalAuthorityEnabled.
func (a *AuthzService) devLocalAuthorityEnabled() bool {
	if a == nil || a.devLocalAuthority == nil {
		return false
	}
	return a.devLocalAuthority()
}

// setDevLocalAuthorityForCensus sets the dev-local authority provider for a
// dedicated, unshared census run (LaunchDeliveryCensus). Unexported and pinned
// to LaunchDeliveryCensus by authz_internal_setters_guard_test.go.
func (a *AuthzService) setDevLocalAuthorityForCensus(enabled bool) {
	a.devLocalAuthority = func() bool { return enabled }
}
