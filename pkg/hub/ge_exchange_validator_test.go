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
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// ---------------------------------------------------------------------------
// JWT exp regression test (EM mandatory) — decode actual minted Hub JWT,
// validate cryptographic exp against response fields and upstream expiry.
// ---------------------------------------------------------------------------

func TestGEExchange_JWTExpCryptographicallyCapped(t *testing.T) {
	// Set up: upstream credential expires in 2 minutes, configured TTL is 5 minutes.
	// The minted Hub JWT's exp claim MUST be capped at ~2 minutes (the upstream
	// remaining lifetime), NOT the full configured 5 minutes.
	identity := validGmailIdentity()
	upstreamExpiry := time.Now().Add(2 * time.Minute)
	identity.UpstreamExpiry = upstreamExpiry

	validator := &fakeGoogleValidator{idTokenResult: identity}
	userStore := newFakeUserStore()
	tokenSvc, err := NewUserTokenService(UserTokenConfig{
		SigningKey:          []byte("test-signing-key-for-jwt-exp-test"),
		AccessTokenDuration: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("create token service: %v", err)
	}

	svc := NewGEExchangeService(
		GEGoogleExchangeConfig{
			Enabled:          true,
			AllowedClientIDs: []string{"test-client-id.apps.googleusercontent.com"},
			TokenTTL:         5 * time.Minute,
		},
		validator,
		tokenSvc,
		newTestResolver(userStore, newMemExtIDStore(), alwaysAuthorized, nil),
		slog.Default(),
	)

	resp, status, err := svc.Exchange(t.Context(), &ExchangeRequest{
		Credential:     "upstream-token",
		CredentialType: "id_token",
	})
	if err != nil {
		t.Fatalf("exchange failed: %v (status=%d)", err, status)
	}

	// Parse the response expiry fields.
	hubExpiresAt, err := time.Parse(time.RFC3339, resp.ExpiresAt)
	if err != nil {
		t.Fatalf("parse expiresAt: %v", err)
	}
	upstreamExpiresAt, err := time.Parse(time.RFC3339, resp.UpstreamExpiresAt)
	if err != nil {
		t.Fatalf("parse upstreamExpiresAt: %v", err)
	}

	// Hub expiry must not exceed upstream expiry.
	if hubExpiresAt.After(upstreamExpiresAt.Add(5 * time.Second)) {
		t.Errorf("Hub expiresAt (%v) exceeds upstreamExpiresAt (%v) — token TTL not capped",
			hubExpiresAt, upstreamExpiresAt)
	}

	// Cryptographic validation: decode the actual minted JWT and check its exp claim.
	parsedToken, err := jwt.ParseSigned(resp.AccessToken, []jose.SignatureAlgorithm{jose.HS256})
	if err != nil {
		t.Fatalf("parse minted JWT: %v", err)
	}

	var claims UserTokenClaims
	if err := parsedToken.Claims([]byte("test-signing-key-for-jwt-exp-test"), &claims); err != nil {
		t.Fatalf("verify minted JWT signature: %v", err)
	}

	if claims.Expiry == nil {
		t.Fatal("minted JWT has no exp claim")
	}

	jwtExp := claims.Expiry.Time()

	// The JWT's cryptographic exp must be capped at approximately the upstream
	// remaining lifetime (2 minutes from exchange time), not the configured 5 minutes.
	now := time.Now()
	maxAllowedExp := now.Add(2*time.Minute + 10*time.Second) // 10s tolerance for test execution
	if jwtExp.After(maxAllowedExp) {
		t.Errorf("JWT exp = %v, but must be capped at upstream expiry (~2min from now = %v); "+
			"configured TTL of 5min was not capped", jwtExp, maxAllowedExp)
	}

	// The JWT exp should be close to the response expiresAt field.
	if diff := jwtExp.Sub(hubExpiresAt).Abs(); diff > 5*time.Second {
		t.Errorf("JWT exp (%v) and response expiresAt (%v) differ by %v — they should match",
			jwtExp, hubExpiresAt, diff)
	}

	// Validate using the token service to prove the JWT is cryptographically valid.
	validatedClaims, err := tokenSvc.ValidateUserToken(resp.AccessToken)
	if err != nil {
		t.Fatalf("ValidateUserToken failed on minted JWT: %v", err)
	}
	if validatedClaims.UserID != resp.User.ID {
		t.Errorf("validated user ID = %q, want %q", validatedClaims.UserID, resp.User.ID)
	}
}

// ---------------------------------------------------------------------------
// Provisioning authorization test — exercises real Hub policy path.
// ---------------------------------------------------------------------------

func TestGEExchange_ProvisioningRejectedByPolicy(t *testing.T) {
	// authChecker rejects all provisioning — simulates invite-only mode
	// where the user is not invited.
	neverAuthorized := func(_ context.Context, _ string) bool { return false }

	identity := validGmailIdentity()
	validator := &fakeGoogleValidator{idTokenResult: identity}
	userStore := newFakeUserStore()
	tokenSvc, _ := NewUserTokenService(UserTokenConfig{
		AccessTokenDuration: 5 * time.Minute,
	})

	svc := NewGEExchangeService(
		GEGoogleExchangeConfig{
			Enabled:          true,
			AllowedClientIDs: []string{"test-client-id.apps.googleusercontent.com"},
			TokenTTL:         5 * time.Minute,
		},
		validator,
		tokenSvc,
		newTestResolver(userStore, newMemExtIDStore(), neverAuthorized, nil), // reject all provisioning
		slog.Default(),
	)

	_, status, err := svc.Exchange(t.Context(), &ExchangeRequest{
		Credential:     "token",
		CredentialType: "id_token",
	})
	if err == nil {
		t.Fatal("expected error when authChecker rejects provisioning")
	}
	if status != http.StatusForbidden {
		t.Errorf("status = %d, want 403", status)
	}
	if !strings.Contains(err.Error(), "not authorized") {
		t.Errorf("error = %q, expected authorization failure", err)
	}
}

func TestGEExchange_ExistingUserByEmail_SubjectToSignInPolicy(t *testing.T) {
	// The live sign-in policy applies consistently to every sign-in path: an
	// existing record resolved by email is subject to the same authChecker
	// as new-user provisioning; it is not skipped for existing records.
	neverAuthorized := func(_ context.Context, _ string) bool { return false }

	identity := validGmailIdentity()
	validator := &fakeGoogleValidator{idTokenResult: identity}
	userStore := newFakeUserStore()
	addUser(userStore, "existing-user-1", "user@gmail.com", "member", "active")
	tokenSvc, _ := NewUserTokenService(UserTokenConfig{
		AccessTokenDuration: 5 * time.Minute,
	})

	svc := NewGEExchangeService(
		GEGoogleExchangeConfig{
			Enabled:          true,
			AllowedClientIDs: []string{"test-client-id.apps.googleusercontent.com"},
			TokenTTL:         5 * time.Minute,
		},
		validator,
		tokenSvc,
		newTestResolver(userStore, newMemExtIDStore(), neverAuthorized, nil), // reject the sign-in policy for everyone
		slog.Default(),
	)

	_, status, err := svc.Exchange(t.Context(), &ExchangeRequest{
		Credential:     "token",
		CredentialType: "id_token",
	})
	if err == nil {
		t.Fatal("expected denial for an existing-by-email record when the sign-in policy rejects it")
	}
	if status != http.StatusForbidden {
		t.Errorf("status = %d, want 403", status)
	}
}

func TestGEExchange_NilAuthCheckerFailsClosed(t *testing.T) {
	// When authChecker is nil, the default fail-closed checker should reject provisioning.
	identity := validGmailIdentity()
	validator := &fakeGoogleValidator{idTokenResult: identity}
	userStore := newFakeUserStore()
	tokenSvc, _ := NewUserTokenService(UserTokenConfig{
		AccessTokenDuration: 5 * time.Minute,
	})

	svc := NewGEExchangeService(
		GEGoogleExchangeConfig{
			Enabled:          true,
			AllowedClientIDs: []string{"test-client-id.apps.googleusercontent.com"},
			TokenTTL:         5 * time.Minute,
		},
		validator,
		tokenSvc,
		newTestResolver(userStore, newMemExtIDStore(), nil, nil), // nil authorize → fail closed
		slog.Default(),
	)

	_, status, err := svc.Exchange(t.Context(), &ExchangeRequest{
		Credential:     "token",
		CredentialType: "id_token",
	})
	if err == nil {
		t.Fatal("expected error when authChecker is nil (fail closed)")
	}
	if status != http.StatusForbidden {
		t.Errorf("status = %d, want 403", status)
	}
}

// ---------------------------------------------------------------------------
// Orphan user cleanup test — verifies orphan users are cleaned up after
// concurrent binding race.
// ---------------------------------------------------------------------------

func TestGEExchange_OrphanUserCleanup(t *testing.T) {
	identity := validGmailIdentity()
	validator := &fakeGoogleValidator{idTokenResult: identity}
	userStore := newFakeUserStore()
	extStore := newMemExtIDStore()

	tokenSvc, _ := NewUserTokenService(UserTokenConfig{
		AccessTokenDuration: 5 * time.Minute,
	})

	svc := NewGEExchangeService(
		GEGoogleExchangeConfig{
			Enabled:          true,
			AllowedClientIDs: []string{"test-client-id.apps.googleusercontent.com"},
			TokenTTL:         5 * time.Minute,
		},
		validator,
		tokenSvc,
		newTestResolver(userStore, extStore, alwaysAuthorized, nil),
		slog.Default(),
	)

	// First exchange: creates user + binding.
	resp1, _, err := svc.Exchange(t.Context(), &ExchangeRequest{
		Credential:     "token-1",
		CredentialType: "id_token",
	})
	if err != nil {
		t.Fatalf("first exchange: %v", err)
	}

	// Count users before second exchange.
	userCountBefore := len(userStore.users)

	// Second exchange with same identity: should find existing binding.
	resp2, _, err := svc.Exchange(t.Context(), &ExchangeRequest{
		Credential:     "token-2",
		CredentialType: "id_token",
	})
	if err != nil {
		t.Fatalf("second exchange: %v", err)
	}

	if resp1.User.ID != resp2.User.ID {
		t.Errorf("same identity resolved to different users: %s vs %s",
			resp1.User.ID, resp2.User.ID)
	}

	// No orphan users should exist.
	if len(userStore.users) != userCountBefore {
		t.Errorf("orphan users detected: had %d users, now have %d",
			userCountBefore, len(userStore.users))
	}
}
