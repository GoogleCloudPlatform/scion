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

package googleid

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Production Google credential validator tests.
//
// These tests use httptest.Server + real NewGoogleCredentialValidator with a
// pinned fake network transport. They exercise the real RS256 signature
// verification, JWKS cache, tokeninfo/userinfo cross-check, and all fail-closed
// policy paths through the production implementation — not a mock interface.
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// ID Token tests — cryptographic signature verification through production code
// ---------------------------------------------------------------------------

func TestProductionValidator_IDToken_ValidSignature(t *testing.T) {
	kp := newGIDTestKeyPair("test-kid-1")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("tokeninfo should not be called for ID token validation")
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("userinfo should not be called for ID token validation")
		}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	claims := gidValidIDTokenClaims()
	token := gidSignIDToken(kp, claims)

	identity, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err != nil {
		t.Fatalf("ValidateIDToken failed: %v", err)
	}

	if identity.Subject != "google-sub-test-123" {
		t.Errorf("subject = %q, want %q", identity.Subject, "google-sub-test-123")
	}
	if identity.Email != "user@gmail.com" {
		t.Errorf("email = %q, want %q", identity.Email, "user@gmail.com")
	}
	if !identity.EmailVerified {
		t.Error("expected email_verified=true")
	}
	if identity.DisplayName != "Test User" {
		t.Errorf("displayName = %q, want %q", identity.DisplayName, "Test User")
	}
	if identity.Issuer != GoogleCanonicalIssuer {
		t.Errorf("issuer = %q, want %q", identity.Issuer, GoogleCanonicalIssuer)
	}
	if identity.UpstreamExpiry.IsZero() {
		t.Error("expected non-zero upstream expiry")
	}
}

func TestProductionValidator_IDToken_InvalidSignature(t *testing.T) {
	kp1 := newGIDTestKeyPair("signing-key")
	kp2 := newGIDTestKeyPair("wrong-key")

	// JWKS serves kp2's public key, but token is signed with kp1.
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp2)); err != nil { // wrong key
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	token := gidSignIDToken(kp1, gidValidIDTokenClaims())

	_, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error for invalid signature")
	}
	if !strings.Contains(err.Error(), "signature verification failed") {
		t.Errorf("error = %q, expected signature verification failure", err)
	}
}

func TestProductionValidator_IDToken_MissingExp(t *testing.T) {
	kp := newGIDTestKeyPair("test-kid-1")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	claims := gidValidIDTokenClaims()
	delete(claims, "exp") // Remove exp claim
	token := gidSignIDToken(kp, claims)

	_, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error for missing exp claim")
	}
	if !strings.Contains(err.Error(), "missing exp") {
		t.Errorf("error = %q, expected missing exp message", err)
	}
}

func TestProductionValidator_IDToken_ExpiredToken(t *testing.T) {
	kp := newGIDTestKeyPair("test-kid-1")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	claims := gidValidIDTokenClaims()
	claims["exp"] = time.Now().Add(-10 * time.Minute).Unix() // Expired 10 minutes ago
	claims["iat"] = time.Now().Add(-40 * time.Minute).Unix()
	claims["nbf"] = time.Now().Add(-40 * time.Minute).Unix()
	token := gidSignIDToken(kp, claims)

	_, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error for expired token")
	}
}

func TestProductionValidator_IDToken_WrongAudience(t *testing.T) {
	kp := newGIDTestKeyPair("test-kid-1")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	claims := gidValidIDTokenClaims()
	claims["aud"] = "wrong-client-id.apps.googleusercontent.com"
	token := gidSignIDToken(kp, claims)

	_, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error for wrong audience")
	}
	if !strings.Contains(err.Error(), "untrusted") || !strings.Contains(err.Error(), "audience") {
		t.Errorf("error = %q, expected untrusted audience message", err)
	}
}

func TestProductionValidator_IDToken_ServiceAccount(t *testing.T) {
	kp := newGIDTestKeyPair("test-kid-1")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	claims := gidValidIDTokenClaims()
	claims["email"] = "sa@my-project.iam.gserviceaccount.com"
	token := gidSignIDToken(kp, claims)

	// The validator classifies service accounts but does not reject them —
	// rejection (or admission, under other policy) is the caller's
	// responsibility.
	identity, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err != nil {
		t.Fatalf("ValidateIDToken failed: %v", err)
	}
	if !identity.IsServiceAccount {
		t.Error("expected IsServiceAccount=true for a service-account email")
	}
}

// gcvSANumericSub is a realistic Google service-account "sub"/"azp" value: a
// large numeric unique ID, matching what the metadata server and
// iamcredentials.generateIdToken actually issue for SA ID tokens.
// Distinct from auth_external_bearer_sa_test.go's saNumericSub so
// this file has no cross-file test dependency.
const gcvSANumericSub = "999988887777666655554"

// At the validator level — an SA ID token whose azp equals sub (the SA-minted
// shape) validates: aud is checked against allowedClientIDs exactly as for a
// user token (isAllowedAudience, earlier in ValidateIDToken), and the azp/sub
// rule does not additionally reject it.
func TestProductionValidator_IDToken_ServiceAccount_AZPEqualsSub_Valid(t *testing.T) {
	kp := newGIDTestKeyPair("test-kid-1")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	claims := gidValidIDTokenClaims()
	claims["email"] = "worker@my-project.iam.gserviceaccount.com"
	claims["sub"] = gcvSANumericSub
	claims["azp"] = gcvSANumericSub // SA-minted shape: azp == sub
	token := gidSignIDToken(kp, claims)

	identity, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err != nil {
		t.Fatalf("ValidateIDToken failed: %v", err)
	}
	if !identity.IsServiceAccount {
		t.Error("expected IsServiceAccount=true")
	}
	if identity.Audience != "test-client-id.apps.googleusercontent.com" {
		t.Errorf("Audience = %q, want the matched allowed client ID", identity.Audience)
	}
}

// At the validator level, an SA ID token whose azp disagrees with sub is
// rejected, even though its aud is on the allowed list (unlike a user token,
// azp is not treated as the audience for an SA).
func TestProductionValidator_IDToken_ServiceAccount_AZPDiffersFromSub_Rejected(t *testing.T) {
	kp := newGIDTestKeyPair("test-kid-1")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	claims := gidValidIDTokenClaims()
	claims["email"] = "worker@my-project.iam.gserviceaccount.com"
	claims["sub"] = gcvSANumericSub
	claims["azp"] = "test-client-id.apps.googleusercontent.com" // disagrees with sub
	token := gidSignIDToken(kp, claims)

	_, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error: SA azp disagrees with sub")
	}
	if !errors.Is(err, ErrGoogleFieldDisagreement) {
		t.Errorf("error = %v, want ErrGoogleFieldDisagreement", err)
	}
}

// The SA classification must use the verified email, only after the
// signature check and the email_verified gate — an SA-looking email must
// never reach the SA branch (and its different aud/azp rule) via a bad
// signature or an unverified email.
func TestProductionValidator_IDToken_ServiceAccountEmail_Unverified_NeverReachesSABranch(t *testing.T) {
	kp := newGIDTestKeyPair("test-kid-1")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	claims := gidValidIDTokenClaims()
	claims["email"] = "worker@my-project.iam.gserviceaccount.com"
	claims["email_verified"] = false
	claims["sub"] = gcvSANumericSub
	claims["azp"] = gcvSANumericSub // SA-minted shape — would validate if the SA branch ran
	token := gidSignIDToken(kp, claims)

	_, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error: email not verified, regardless of SA-shaped azp/sub")
	}
	if !errors.Is(err, ErrGoogleUnverifiedEmail) {
		t.Errorf("error = %v, want ErrGoogleUnverifiedEmail (the SA branch must not run before this check)", err)
	}
}

func TestProductionValidator_IDToken_ServiceAccountEmail_BadSignature_NeverReachesSABranch(t *testing.T) {
	kp := newGIDTestKeyPair("test-kid-1")
	otherKP := newGIDTestKeyPair("other-kid") // signs the token; JWKS only ever publishes kp.
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	claims := gidValidIDTokenClaims()
	claims["email"] = "worker@my-project.iam.gserviceaccount.com"
	claims["sub"] = gcvSANumericSub
	claims["azp"] = gcvSANumericSub
	token := gidSignIDToken(otherKP, claims) // signed by a key not in the JWKS

	_, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error: signature does not verify against the trusted JWKS")
	}
	if !errors.Is(err, ErrGoogleInvalidCredential) {
		t.Errorf("error = %v, want ErrGoogleInvalidCredential (the SA branch must not run before signature verification)", err)
	}
}

// This is the mutation-killer for "the SA/user split uses the verified email,
// not claim shape": a USER (non-SA) email with an SA-shaped azp==sub and an
// aud that disagrees with azp must still be rejected under the user rule.
// If the SA/user branches were ever selected by shape instead of by
// IsGoogleServiceAccount(email), this token would incorrectly validate (the
// SA rule only checks azp==sub, and aud is separately allowed).
func TestProductionValidator_IDToken_UserToken_SAShapedAzpSub_StillRejected(t *testing.T) {
	kp := newGIDTestKeyPair("test-kid-1")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	claims := gidValidIDTokenClaims()
	claims["email"] = "alice@gmail.com" // definitely not a service account
	claims["sub"] = "1234567890"
	claims["azp"] = "1234567890"                                              // == sub: would pass the SA rule if mis-routed
	claims["aud"] = "some-other-allowed-client-id.apps.googleusercontent.com" // != azp
	token := gidSignIDToken(kp, claims)

	_, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com", "some-other-allowed-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error: user token's aud disagrees with azp, even though azp == sub")
	}
	if !errors.Is(err, ErrGoogleFieldDisagreement) {
		t.Errorf("error = %v, want ErrGoogleFieldDisagreement", err)
	}
}

func TestProductionValidator_IDToken_UnverifiedEmail(t *testing.T) {
	kp := newGIDTestKeyPair("test-kid-1")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	claims := gidValidIDTokenClaims()
	claims["email_verified"] = false
	token := gidSignIDToken(kp, claims)

	_, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error for unverified email")
	}
	if !strings.Contains(err.Error(), "not verified") {
		t.Errorf("error = %q, expected email not verified message", err)
	}
}

func TestProductionValidator_IDToken_JWKSForceRefresh(t *testing.T) {
	kp1 := newGIDTestKeyPair("old-kid")
	kp2 := newGIDTestKeyPair("new-kid") // New key after rotation

	callCount := 0
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			w.Header().Set("Content-Type", "application/json")
			if callCount == 1 {
				// First call: only old key
				if _, err := w.Write(gidJWKSJSON(kp1)); err != nil {
					t.Errorf("write initial JWKS response: %v", err)
				}
			} else {
				// Force refresh: include new key
				if _, err := w.Write(gidJWKSJSON(kp1, kp2)); err != nil {
					t.Errorf("write refreshed JWKS response: %v", err)
				}
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	// Sign with old key first to warm the cache.
	token1 := gidSignIDToken(kp1, gidValidIDTokenClaims())
	_, err := validator.ValidateIDToken(t.Context(), token1,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err != nil {
		t.Fatalf("first validation failed: %v", err)
	}

	// Push the cache timestamp back beyond the 30-second force-refresh rate limit
	// so that the rotation test can actually trigger a refetch.
	if gcv, ok := validator.(*HTTPGoogleCredentialValidator); ok {
		gcv.jwksCache.mu.Lock()
		gcv.jwksCache.fetchedAt = time.Now().Add(-1 * time.Minute)
		gcv.jwksCache.mu.Unlock()
	}

	// Sign with new key — cache only has old key. Should force-refresh and succeed.
	token2 := gidSignIDToken(kp2, gidValidIDTokenClaims())
	identity, err := validator.ValidateIDToken(t.Context(), token2,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err != nil {
		t.Fatalf("validation after JWKS rotation failed: %v", err)
	}
	if identity.Subject != "google-sub-test-123" {
		t.Errorf("subject after rotation = %q, want %q", identity.Subject, "google-sub-test-123")
	}
	if callCount < 2 {
		t.Errorf("expected at least 2 JWKS fetches (initial + force refresh), got %d", callCount)
	}
}

// ---------------------------------------------------------------------------
// Error classification. Google's tokeninfo/userinfo
// 400/401 (and a 200 body carrying an "error" field) must map to
// ErrGoogleInvalidCredential (401, negatively cacheable); a failed JWKS
// forceRefresh (network/5xx/cancelled) must map to ErrGoogleUpstreamError
// (503, never negatively cached) rather than ErrGoogleInvalidCredential.
// ---------------------------------------------------------------------------

func TestProductionValidator_AccessToken_TokenInfo400_InvalidCredential(t *testing.T) {
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("JWKS must not be called for an access token") }),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": "invalid_token"})
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("userinfo must not be called when tokeninfo fails")
		}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	_, err := validator.ValidateAccessToken(t.Context(), "an-expired-or-revoked-token",
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, ErrGoogleInvalidCredential) {
		t.Errorf("error = %v, want ErrGoogleInvalidCredential (tokeninfo 400 is Google rejecting the credential, not an upstream fault)", err)
	}
	if errors.Is(err, ErrGoogleUpstreamError) {
		t.Error("error must not also be ErrGoogleUpstreamError: that would map to 503 and skip the negative cache for the most common real rejection")
	}
}

// TestProductionValidator_AccessToken_TokenInfo200WithErrorBody_InvalidCredential
// covers the case where a 200 response can still carry a
// body-level credential rejection via the tokeninfo response's
// error_description field (GoogleTokenInfoResponse.Error's actual json tag —
// not "error", which the 400-status test above uses only incidentally,
// since a 400 is rejected on status alone before the body is ever parsed).
// This is the one branch that is otherwise unreachable by any other test:
// mutating its ErrGoogleInvalidCredential to ErrGoogleUpstreamError is
// caught only by this test.
func TestProductionValidator_AccessToken_TokenInfo200WithErrorBody_InvalidCredential(t *testing.T) {
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("JWKS must not be called for an access token") }),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"error_description": "Invalid Value"})
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("userinfo must not be called when tokeninfo reports an error")
		}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	_, err := validator.ValidateAccessToken(t.Context(), "token",
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, ErrGoogleInvalidCredential) {
		t.Errorf("error = %v, want ErrGoogleInvalidCredential (a 200 body carrying error_description is still Google rejecting the credential)", err)
	}
	if errors.Is(err, ErrGoogleUpstreamError) {
		t.Error("error must not also be ErrGoogleUpstreamError")
	}
}

func TestProductionValidator_AccessToken_TokenInfo5xx_UpstreamError(t *testing.T) {
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) }),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("userinfo must not be called when tokeninfo fails")
		}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	_, err := validator.ValidateAccessToken(t.Context(), "token",
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, ErrGoogleUpstreamError) {
		t.Errorf("error = %v, want ErrGoogleUpstreamError", err)
	}
	if errors.Is(err, ErrGoogleInvalidCredential) {
		t.Error("error must not also be ErrGoogleInvalidCredential: a tokeninfo 5xx is an upstream fault, not a credential verdict")
	}
}

func TestProductionValidator_AccessToken_UserInfo400_InvalidCredential(t *testing.T) {
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"azp": "test-client-id.apps.googleusercontent.com",
				"aud": "test-client-id.apps.googleusercontent.com",
				"sub": "sub-1", "email": "user@gmail.com", "expires_in": 3600,
			})
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	_, err := validator.ValidateAccessToken(t.Context(), "token",
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, ErrGoogleInvalidCredential) {
		t.Errorf("error = %v, want ErrGoogleInvalidCredential", err)
	}
	if errors.Is(err, ErrGoogleUpstreamError) {
		t.Error("error must not also be ErrGoogleUpstreamError")
	}
}

// TestProductionValidator_IDToken_ForceRefreshFailure_UpstreamError proves a
// failed forceRefresh (the signing key genuinely could not be re-fetched) is
// ErrGoogleUpstreamError, not ErrGoogleInvalidCredential — the mislabel would
// make a transient JWKS blip negatively cacheable, refusing a validly-signed
// token (signed with a newly rotated key) for negTTL seconds afterwards.
func TestProductionValidator_IDToken_ForceRefreshFailure_UpstreamError(t *testing.T) {
	kp1 := newGIDTestKeyPair("kid-1")
	rotatedKP := newGIDTestKeyPair("kid-2") // signs the token; never served successfully

	var jwksCalls atomic.Int64
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if jwksCalls.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(gidJWKSJSON(kp1)) // primes the cache without rotatedKP
				return
			}
			w.WriteHeader(http.StatusInternalServerError) // every force-refresh attempt fails
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	if _, err := validator.ValidateIDToken(t.Context(), gidSignIDToken(kp1, gidValidIDTokenClaims()),
		[]string{"test-client-id.apps.googleusercontent.com"}); err != nil {
		t.Fatalf("priming call: %v", err)
	}

	// Age the cache past forceRefresh's own 30s throttle, exactly like
	// TestProductionValidator_IDToken_JWKSForceRefresh does, so the next
	// verification failure actually attempts a network fetch instead of
	// silently reusing the stale (already known not to verify) keys.
	gcv := validator.(*HTTPGoogleCredentialValidator)
	gcv.jwksCache.mu.Lock()
	gcv.jwksCache.fetchedAt = time.Now().Add(-1 * time.Minute)
	gcv.jwksCache.mu.Unlock()

	token := gidSignIDToken(rotatedKP, gidValidIDTokenClaims())
	_, err := validator.ValidateIDToken(t.Context(), token, []string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, ErrGoogleUpstreamError) {
		t.Errorf("error = %v, want ErrGoogleUpstreamError (a failed JWKS refresh is an upstream fault, not an invalid credential)", err)
	}
	if errors.Is(err, ErrGoogleInvalidCredential) {
		t.Error("error must not also be ErrGoogleInvalidCredential: that would make a transient JWKS blip negatively cacheable, " +
			"refusing a validly-signed token for negTTL seconds")
	}
}

func TestProductionValidator_IDToken_JWKSRedirectRejected(t *testing.T) {
	// JWKS server returns a 302 redirect. The production validator's httpClient
	// has CheckRedirect that rejects redirects to pinned endpoints.
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://evil.example.com/jwks", http.StatusFound)
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	kp := newGIDTestKeyPair("test-kid")
	token := gidSignIDToken(kp, gidValidIDTokenClaims())

	_, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error when JWKS endpoint redirects")
	}
	// The error chain should include the redirect rejection or a fetch failure.
}

func TestProductionValidator_IDToken_BareIssuerAccepted(t *testing.T) {
	kp := newGIDTestKeyPair("test-kid-1")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	claims := gidValidIDTokenClaims()
	claims["iss"] = GoogleIssuerBare // "accounts.google.com" (bare form)
	token := gidSignIDToken(kp, claims)

	identity, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err != nil {
		t.Fatalf("bare issuer should be accepted: %v", err)
	}
	// Canonical issuer should be used in the result.
	if identity.Issuer != GoogleCanonicalIssuer {
		t.Errorf("issuer = %q, want canonical %q", identity.Issuer, GoogleCanonicalIssuer)
	}
}

func TestProductionValidator_IDToken_AudAzpDisagreement(t *testing.T) {
	kp := newGIDTestKeyPair("test-kid-1")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	claims := gidValidIDTokenClaims()
	claims["aud"] = "client-A.apps.googleusercontent.com"
	claims["azp"] = "client-B.apps.googleusercontent.com" // disagrees with aud
	token := gidSignIDToken(kp, claims)

	_, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"client-A.apps.googleusercontent.com", "client-B.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error for aud/azp disagreement — even if both are individually allowed")
	}
	if !strings.Contains(err.Error(), "disagree") || !strings.Contains(err.Error(), "differs") {
		t.Errorf("error = %q, expected field disagreement message", err)
	}
}

// ---------------------------------------------------------------------------
// Access Token tests — tokeninfo/userinfo through production code
// ---------------------------------------------------------------------------

func TestProductionValidator_AccessToken_ValidExchange(t *testing.T) {
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("JWKS should not be called for access token validation")
		}),
		// tokeninfo endpoint
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" {
				t.Errorf("tokeninfo method = %s, want POST", r.Method)
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{
				"azp":            "test-client-id.apps.googleusercontent.com",
				"aud":            "test-client-id.apps.googleusercontent.com",
				"sub":            "google-sub-access-456",
				"email":          "user@gmail.com",
				"email_verified": "true", // String form — tests FlexBool
				"expires_in":     3600,
				"scope":          "openid email profile",
				"access_type":    "online",
			}); err != nil {
				t.Errorf("encode tokeninfo response: %v", err)
			}
		}),
		// userinfo endpoint
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{
				"sub":            "google-sub-access-456",
				"email":          "user@gmail.com",
				"email_verified": true, // Boolean form
				"name":           "Access User",
				"picture":        "https://example.com/photo.jpg",
			}); err != nil {
				t.Errorf("encode userinfo response: %v", err)
			}
		}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	identity, err := validator.ValidateAccessToken(t.Context(), "test-access-token",
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err != nil {
		t.Fatalf("ValidateAccessToken failed: %v", err)
	}

	if identity.Subject != "google-sub-access-456" {
		t.Errorf("subject = %q, want %q", identity.Subject, "google-sub-access-456")
	}
	if identity.Email != "user@gmail.com" {
		t.Errorf("email = %q, want %q", identity.Email, "user@gmail.com")
	}
	if identity.Audience != "test-client-id.apps.googleusercontent.com" {
		t.Errorf("audience = %q, want %q", identity.Audience, "test-client-id.apps.googleusercontent.com")
	}
	if identity.DisplayName != "Access User" {
		t.Errorf("displayName = %q, want %q", identity.DisplayName, "Access User")
	}
}

func TestProductionValidator_AccessToken_AzpAudDisagreement(t *testing.T) {
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{
				"azp":        "client-A.apps.googleusercontent.com",
				"aud":        "client-B.apps.googleusercontent.com", // disagreement
				"sub":        "sub-1",
				"email":      "user@gmail.com",
				"expires_in": 3600,
			}); err != nil {
				t.Errorf("encode tokeninfo response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	_, err := validator.ValidateAccessToken(t.Context(), "token",
		[]string{"client-A.apps.googleusercontent.com", "client-B.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error for aud/azp disagreement — even if both individually allowed")
	}
	if !strings.Contains(err.Error(), "differs") {
		t.Errorf("error = %q, expected field disagreement message", err)
	}
}

func TestProductionValidator_AccessToken_MissingAzp(t *testing.T) {
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{
				// No azp field
				"aud":        "test-client-id.apps.googleusercontent.com",
				"sub":        "sub-1",
				"email":      "user@gmail.com",
				"expires_in": 3600,
			}); err != nil {
				t.Errorf("encode tokeninfo response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	_, err := validator.ValidateAccessToken(t.Context(), "token",
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error for missing azp")
	}
	if !strings.Contains(err.Error(), "azp") {
		t.Errorf("error = %q, expected azp-related message", err)
	}
}

func TestProductionValidator_AccessToken_SubDisagreement(t *testing.T) {
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{
				"azp":        "test-client-id.apps.googleusercontent.com",
				"aud":        "test-client-id.apps.googleusercontent.com",
				"sub":        "sub-from-tokeninfo",
				"email":      "user@gmail.com",
				"expires_in": 3600,
			}); err != nil {
				t.Errorf("encode tokeninfo response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{
				"sub":            "sub-from-userinfo", // different!
				"email":          "user@gmail.com",
				"email_verified": true,
				"name":           "User",
			}); err != nil {
				t.Errorf("encode userinfo response: %v", err)
			}
		}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	_, err := validator.ValidateAccessToken(t.Context(), "token",
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error for sub disagreement between tokeninfo and userinfo")
	}
	if !strings.Contains(err.Error(), "disagree") || !strings.Contains(err.Error(), "sub") {
		t.Errorf("error = %q, expected sub disagreement message", err)
	}
}

func TestProductionValidator_AccessToken_ExpiredToken(t *testing.T) {
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{
				"azp":        "test-client-id.apps.googleusercontent.com",
				"aud":        "test-client-id.apps.googleusercontent.com",
				"sub":        "sub-1",
				"expires_in": 0, // no remaining lifetime
			}); err != nil {
				t.Errorf("encode tokeninfo response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	_, err := validator.ValidateAccessToken(t.Context(), "token",
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error for expired access token")
	}
	if !strings.Contains(err.Error(), "lifetime") {
		t.Errorf("error = %q, expected no remaining lifetime message", err)
	}
}

func TestProductionValidator_AccessToken_ServiceAccount(t *testing.T) {
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{
				"azp":        "test-client-id.apps.googleusercontent.com",
				"aud":        "test-client-id.apps.googleusercontent.com",
				"sub":        "sa-sub",
				"email":      "sa@my-project.iam.gserviceaccount.com",
				"expires_in": 3600,
			}); err != nil {
				t.Errorf("encode tokeninfo response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{
				"sub":            "sa-sub",
				"email":          "sa@my-project.iam.gserviceaccount.com",
				"email_verified": true,
			}); err != nil {
				t.Errorf("encode userinfo response: %v", err)
			}
		}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	// The validator classifies service accounts but does not reject them —
	// rejection (or admission, under other policy) is the caller's
	// responsibility.
	identity, err := validator.ValidateAccessToken(t.Context(), "sa-token",
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err != nil {
		t.Fatalf("ValidateAccessToken failed: %v", err)
	}
	if !identity.IsServiceAccount {
		t.Error("expected IsServiceAccount=true for a service-account email")
	}
}

// ---------------------------------------------------------------------------
// Tokeninfo schema pinning (Required #6) — azp/aud are the correct field
// names for https://oauth2.googleapis.com/tokeninfo, NOT issued_to/audience.
// ---------------------------------------------------------------------------

func TestProductionValidator_TokenInfoSchema_FieldTypes(t *testing.T) {
	// This test verifies that the production validator correctly decodes a
	// representative Google tokeninfo response using the documented field names.
	// Per https://oauth2.googleapis.com/tokeninfo the fields are:
	//   azp: authorized party (issued-to client)
	//   aud: audience
	//   sub: stable subject
	//   email: email address
	//   email_verified: bool or string "true"/"false"
	//   expires_in: integer seconds
	//   scope: space-separated scopes
	//   access_type: "online" or "offline"
	//
	// Note: The older v2 endpoint used "issued_to" and "audience", but the
	// current OAuth2 endpoint uses "azp" and "aud".

	t.Run("azp_is_authoritative_issued_client", func(t *testing.T) {
		endpoints := newGIDTestEndpoints(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				// Representative response with all documented fields.
				if err := json.NewEncoder(w).Encode(map[string]interface{}{
					"azp":            "authorized-client.apps.googleusercontent.com",
					"aud":            "authorized-client.apps.googleusercontent.com",
					"sub":            "sub-schema-test",
					"email":          "user@gmail.com",
					"email_verified": "true", // string form
					"expires_in":     1800,
					"scope":          "openid https://www.googleapis.com/auth/userinfo.email",
					"access_type":    "online",
				}); err != nil {
					t.Errorf("encode tokeninfo response: %v", err)
				}
			}),
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(map[string]interface{}{
					"sub":            "sub-schema-test",
					"email":          "user@gmail.com",
					"email_verified": true,
					"name":           "Schema User",
				}); err != nil {
					t.Errorf("encode userinfo response: %v", err)
				}
			}),
		)
		defer endpoints.close()

		validator := newGIDTestValidator(endpoints)
		identity, err := validator.ValidateAccessToken(t.Context(), "schema-test-token",
			[]string{"authorized-client.apps.googleusercontent.com"})
		if err != nil {
			t.Fatalf("ValidateAccessToken failed: %v", err)
		}
		// The azp field is used as the authoritative audience in the identity.
		if identity.Audience != "authorized-client.apps.googleusercontent.com" {
			t.Errorf("audience = %q, expected azp value", identity.Audience)
		}
	})

	t.Run("issued_to_field_is_not_decoded", func(t *testing.T) {
		// If a response used "issued_to" instead of "azp", it would not be
		// decoded because the struct tag is json:"azp". This test verifies
		// that the validator fails closed (missing azp) in that scenario.
		endpoints := newGIDTestEndpoints(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(map[string]interface{}{
					"issued_to":  "test-client.apps.googleusercontent.com", // wrong field name
					"audience":   "test-client.apps.googleusercontent.com", // wrong field name
					"sub":        "sub-1",
					"email":      "user@gmail.com",
					"expires_in": 3600,
				}); err != nil {
					t.Errorf("encode tokeninfo response: %v", err)
				}
			}),
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		)
		defer endpoints.close()

		validator := newGIDTestValidator(endpoints)
		_, err := validator.ValidateAccessToken(t.Context(), "wrong-schema-token",
			[]string{"test-client.apps.googleusercontent.com"})
		if err == nil {
			t.Fatal("expected error when tokeninfo uses wrong field names (issued_to/audience instead of azp/aud)")
		}
		// Should fail because azp is empty.
		if !strings.Contains(err.Error(), "azp") {
			t.Errorf("error = %q, expected azp-related failure", err)
		}
	})

	t.Run("email_verified_as_string", func(t *testing.T) {
		// Google's tokeninfo endpoint sometimes returns email_verified as a
		// string rather than a native boolean. Verify FlexBool handles this.
		var resp GoogleTokenInfoResponse
		body := `{"azp":"client","aud":"client","sub":"s","email":"a@gmail.com","email_verified":"true","expires_in":3600}`
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatalf("unmarshal tokeninfo: %v", err)
		}
		if resp.EmailVerified == nil || !bool(*resp.EmailVerified) {
			t.Error("expected email_verified=true from string form")
		}
		if resp.AZP != "client" {
			t.Errorf("azp = %q, want %q", resp.AZP, "client")
		}
		if resp.AUD != "client" {
			t.Errorf("aud = %q, want %q", resp.AUD, "client")
		}
	})

	t.Run("email_verified_as_bool", func(t *testing.T) {
		var resp GoogleTokenInfoResponse
		body := `{"azp":"client","aud":"client","sub":"s","email":"a@gmail.com","email_verified":true,"expires_in":3600}`
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatalf("unmarshal tokeninfo: %v", err)
		}
		if resp.EmailVerified == nil || !bool(*resp.EmailVerified) {
			t.Error("expected email_verified=true from boolean form")
		}
	})
}

// ---------------------------------------------------------------------------
// FlexInt64 — expires_in as string through production validator.
// ---------------------------------------------------------------------------

func TestProductionValidator_AccessToken_ExpiresInAsString(t *testing.T) {
	// Google's tokeninfo may return expires_in as a JSON string ("3600")
	// instead of a number (3600). Verify the production validator handles this.
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{
				"azp":            "test-client.apps.googleusercontent.com",
				"aud":            "test-client.apps.googleusercontent.com",
				"sub":            "sub-string-expiry",
				"email":          "user@gmail.com",
				"email_verified": "true",
				"expires_in":     "1800", // string form, not number
				"scope":          "openid email",
				"access_type":    "online",
			}); err != nil {
				t.Errorf("encode tokeninfo response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]interface{}{
				"sub":            "sub-string-expiry",
				"email":          "user@gmail.com",
				"email_verified": true,
				"name":           "String Expiry User",
			}); err != nil {
				t.Errorf("encode userinfo response: %v", err)
			}
		}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)
	identity, err := validator.ValidateAccessToken(t.Context(), "string-expiry-token",
		[]string{"test-client.apps.googleusercontent.com"})
	if err != nil {
		t.Fatalf("ValidateAccessToken with string expires_in failed: %v", err)
	}
	if identity.Subject != "sub-string-expiry" {
		t.Errorf("subject = %q, want %q", identity.Subject, "sub-string-expiry")
	}
	// Verify expiry is set (within 30min from now since expires_in=1800).
	if identity.UpstreamExpiry.IsZero() {
		t.Error("upstream expiry should be set from string-form expires_in")
	}
	expectedExpiry := time.Now().Add(1800 * time.Second)
	if identity.UpstreamExpiry.Before(expectedExpiry.Add(-5*time.Second)) ||
		identity.UpstreamExpiry.After(expectedExpiry.Add(5*time.Second)) {
		t.Errorf("upstream expiry = %v, expected ~%v", identity.UpstreamExpiry, expectedExpiry)
	}
}

// ---------------------------------------------------------------------------
// ID Token remaining-lifetime boundary tests.
// ---------------------------------------------------------------------------

func TestProductionValidator_IDToken_ExpiredWithinSkew(t *testing.T) {
	// Token that expired 30s ago — within the 2min skew window, so jwt.Validate
	// passes. But remaining <= 0, so the validator rejects with NoRemainingLifetime.
	kp := newGIDTestKeyPair("skew-kid")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	claims := gidValidIDTokenClaims()
	claims["exp"] = time.Now().Add(-30 * time.Second).Unix() // expired 30s ago
	claims["iat"] = time.Now().Add(-35 * time.Minute).Unix()
	claims["nbf"] = time.Now().Add(-35 * time.Minute).Unix()
	token := gidSignIDToken(kp, claims)

	validator := newGIDTestValidator(endpoints)
	_, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err == nil {
		t.Fatal("expected error for token expired within skew window")
	}
	if !strings.Contains(err.Error(), "no remaining usable lifetime") {
		t.Errorf("error = %q, expected NoRemainingLifetime", err)
	}
}

func TestProductionValidator_IDToken_PositiveRemaining(t *testing.T) {
	// Token that expires in 10s — positive remaining, should pass.
	kp := newGIDTestKeyPair("remaining-kid")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	claims := gidValidIDTokenClaims()
	claims["exp"] = time.Now().Add(10 * time.Second).Unix()
	token := gidSignIDToken(kp, claims)

	validator := newGIDTestValidator(endpoints)
	identity, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err != nil {
		t.Fatalf("ValidateIDToken failed for token with 10s remaining: %v", err)
	}
	if identity.Subject != "google-sub-test-123" {
		t.Errorf("subject = %q, want %q", identity.Subject, "google-sub-test-123")
	}
}

func TestProductionValidator_IDToken_LongRemaining(t *testing.T) {
	// Token that expires in 2min — well within range, should pass.
	kp := newGIDTestKeyPair("long-remaining-kid")
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	claims := gidValidIDTokenClaims()
	claims["exp"] = time.Now().Add(2 * time.Minute).Unix()
	token := gidSignIDToken(kp, claims)

	validator := newGIDTestValidator(endpoints)
	identity, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err != nil {
		t.Fatalf("ValidateIDToken failed for token with 2min remaining: %v", err)
	}
	if identity.Subject != "google-sub-test-123" {
		t.Errorf("subject = %q, want %q", identity.Subject, "google-sub-test-123")
	}
}

// ---------------------------------------------------------------------------
// JWKS DoS verification — bounded rate-limited force-refresh.
// ---------------------------------------------------------------------------

func TestProductionValidator_JWKS_ForceRefreshRateLimited(t *testing.T) {
	kp1 := newGIDTestKeyPair("valid-kid")

	fetchCount := 0
	endpoints := newGIDTestEndpoints(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fetchCount++
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(gidJWKSJSON(kp1)); err != nil {
				t.Errorf("write JWKS response: %v", err)
			}
		}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	)
	defer endpoints.close()

	validator := newGIDTestValidator(endpoints)

	// Warm the cache with a valid token.
	token := gidSignIDToken(kp1, gidValidIDTokenClaims())
	_, err := validator.ValidateIDToken(t.Context(), token,
		[]string{"test-client-id.apps.googleusercontent.com"})
	if err != nil {
		t.Fatalf("initial validation failed: %v", err)
	}

	initialFetches := fetchCount

	// Now try to force many JWKS refreshes by using unknown kids.
	// The rate limiter (30s) should prevent excessive fetches.
	unknownKP := newGIDTestKeyPair("unknown-kid")
	for i := 0; i < 10; i++ {
		unknownToken := gidSignIDToken(unknownKP, gidValidIDTokenClaims())
		if _, err := validator.ValidateIDToken(t.Context(), unknownToken,
			[]string{"test-client-id.apps.googleusercontent.com"}); err == nil {
			t.Errorf("validation %d unexpectedly accepted token with unknown key", i)
		}
	}

	// Should have at most 2 additional fetches: the initial get() call + one
	// force-refresh. The rate limiter (30s window) prevents additional ones.
	additionalFetches := fetchCount - initialFetches
	if additionalFetches > 3 {
		t.Errorf("expected at most 3 additional JWKS fetches due to rate limiting, got %d", additionalFetches)
	}
}
