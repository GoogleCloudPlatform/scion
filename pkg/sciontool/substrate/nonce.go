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

package substrate

import "crypto/subtle"

// NonceVerifier authenticates the bearer token presented to
// POST /scion/v1/bootstrap. substrate-runtime.md §5.2 documents two modes:
//
//   - ActorJWTNonceVerifier (default in production): verifies a short-lived
//     actor JWT minted by the broker via ateapi's Control.MintActorJwt RPC
//     against Substrate's OIDC JWKS, expected issuer/audience, and the
//     atelet-projected actor identity files under /run/ate/actor;
//   - FirstBootstrapWinsVerifier (explicit legacy fallback): accepts any
//     non-empty bearer token on the first bootstrap call, relying on
//     atenet-router SPIFFE mTLS and enforcing NetworkPolicies.
//
// Server defaults to DenyAllNonceVerifier (fail-closed) so callers must
// explicitly configure a verifier.
type NonceVerifier interface {
	// VerifyNonce reports whether token is accepted as the bootstrap nonce.
	// It is called once, before the single-shot bootstrap check.
	VerifyNonce(token string) bool
}

// DenyAllNonceVerifier fails closed by rejecting every bootstrap token.
// Server uses it as the default when no verifier is configured so an
// unconfigured server can never accept an unauthenticated bootstrap request.
type DenyAllNonceVerifier struct{}

// VerifyNonce always returns false.
func (DenyAllNonceVerifier) VerifyNonce(string) bool { return false }

// FirstBootstrapWinsVerifier implements the explicit legacy fallback
// (substrate-runtime.md §5.2): it accepts any bearer token, including an empty
// one (handleBootstrap rejects missing/empty bearers before calling the
// verifier). The server's own single-shot bootstrap enforcement (accept only
// the first call) is the only thing standing between an in-cluster caller and
// bootstrap, so this verifier must only be opted into explicitly behind an
// enforcing NetworkPolicy restricting router ingress to the broker namespace.
type FirstBootstrapWinsVerifier struct{}

// VerifyNonce always returns true. See the type doc comment for the
// security assumption this depends on.
func (FirstBootstrapWinsVerifier) VerifyNonce(string) bool { return true }

// StaticNonceVerifier compares the presented bearer token against a fixed
// expected value in constant time (useful for tests and static-token setups).
type StaticNonceVerifier struct {
	Expected string
}

// VerifyNonce reports whether token matches the expected nonce. An empty
// Expected or token never matches.
func (v StaticNonceVerifier) VerifyNonce(token string) bool {
	if token == "" || v.Expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(v.Expected)) == 1
}
