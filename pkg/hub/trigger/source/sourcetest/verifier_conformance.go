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

// Package sourcetest provides reusable conformance test suites for
// app-shaped webhook source implementations in pkg/hub/trigger/source.
package sourcetest

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

// WireVerifierFixture supplies a provider's WireVerifier and request builders
// for RunWireVerifierConformance.
type WireVerifierFixture struct {
	// Verifier is the provider's source.WireVerifier implementation under test.
	Verifier source.WireVerifier
	// Secret is a non-empty signing secret used to sign valid requests.
	Secret string
	// NewValidRequest returns a fresh, validly signed HTTP POST request and
	// its raw body bytes.
	NewValidRequest func(t *testing.T) (*http.Request, []byte)
	// CorruptSignature mutates a valid request so its signature fails
	// authentication (e.g. wrong HMAC digest or malformed signature header).
	CorruptSignature func(r *http.Request)
	// StripSignature removes the provider's signature header(s) from r.
	StripSignature func(r *http.Request)
	// CorruptPostAuthHeaders optionally mutates a validly signed request's
	// provider headers so post-HMAC header validation fails (for example,
	// duplicating an event header or breaking a delivery ID). When non-nil,
	// conformance asserts the verifier returns a classified client sentinel
	// rather than an unclassified error (which RouteDeps maps to 500).
	CorruptPostAuthHeaders func(r *http.Request)
}

func assertNotSkip(t *testing.T, err error) {
	t.Helper()
	var skipErr source.ErrSkip
	if errors.As(err, &skipErr) {
		t.Fatalf("unauthenticated request must never return source.ErrSkip (got %v)", err)
	}
}

func assertClassifiedClientError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected classified client error, got nil")
	}
	assertNotSkip(t, err)
	if !errors.Is(err, source.ErrInvalidSignature) &&
		!errors.Is(err, source.ErrTargetMismatch) &&
		!errors.Is(err, source.ErrInvalidHeaders) &&
		!errors.Is(err, source.ErrInvalidDeliveryID) {
		t.Fatalf("err = %v, want one of source.ErrInvalidSignature, ErrTargetMismatch, ErrInvalidHeaders, or ErrInvalidDeliveryID", err)
	}
}

// RunWireVerifierConformance executes the provider-neutral WireVerifier
// security and contract conformance table against f.Verifier:
//
//   - valid signed delivery succeeds and yields a deterministic non-empty DedupKey
//   - bad signature -> errors.Is(err, source.ErrInvalidSignature), never ErrSkip
//   - missing signature -> errors.Is(err, source.ErrInvalidSignature), never ErrSkip
//   - tampered body -> errors.Is(err, source.ErrInvalidSignature), never ErrSkip
//   - empty secret -> errors.Is(err, source.ErrSecretNotConfigured), never ErrSkip
//   - nil SecretSource -> errors.Is(err, source.ErrSecretNotConfigured), never ErrSkip
//   - empty/missing headers and nil/empty body -> no panic, fails closed, never ErrSkip
//   - nil *http.Request -> no panic, fails closed, never ErrSkip
func RunWireVerifierConformance(t *testing.T, f WireVerifierFixture) {
	t.Helper()
	if f.Verifier == nil {
		t.Fatal("sourcetest.WireVerifierFixture.Verifier is required")
	}
	if f.Secret == "" {
		t.Fatal("sourcetest.WireVerifierFixture.Secret must be non-empty")
	}
	if f.NewValidRequest == nil || f.CorruptSignature == nil || f.StripSignature == nil {
		t.Fatal("sourcetest.WireVerifierFixture request/signature hooks are required")
	}

	validSecrets := source.SecretFunc(func(context.Context) (string, error) {
		return f.Secret, nil
	})

	t.Run("valid_request_succeeds_and_dedup_key_deterministic", func(t *testing.T) {
		req, body := f.NewValidRequest(t)
		d, err := f.Verifier.Verify(req, body, validSecrets)
		if err != nil {
			t.Fatalf("valid request failed Verify: %v", err)
		}
		k1 := f.Verifier.DedupKey(d, body)
		k2 := f.Verifier.DedupKey(d, body)
		if k1 == "" {
			t.Error("DedupKey must be non-empty for a verified delivery")
		}
		if k1 != k2 {
			t.Errorf("DedupKey is non-deterministic: %q vs %q", k1, k2)
		}
	})

	t.Run("bad_signature_returns_ErrInvalidSignature", func(t *testing.T) {
		req, body := f.NewValidRequest(t)
		f.CorruptSignature(req)
		_, err := f.Verifier.Verify(req, body, validSecrets)
		if !errors.Is(err, source.ErrInvalidSignature) {
			t.Fatalf("bad signature err = %v, want source.ErrInvalidSignature", err)
		}
		assertNotSkip(t, err)
	})

	t.Run("missing_signature_returns_ErrInvalidSignature", func(t *testing.T) {
		req, body := f.NewValidRequest(t)
		f.StripSignature(req)
		_, err := f.Verifier.Verify(req, body, validSecrets)
		if !errors.Is(err, source.ErrInvalidSignature) {
			t.Fatalf("missing signature err = %v, want source.ErrInvalidSignature", err)
		}
		assertNotSkip(t, err)
	})

	t.Run("tampered_body_returns_ErrInvalidSignature", func(t *testing.T) {
		req, body := f.NewValidRequest(t)
		tampered := append(append([]byte(nil), body...), ' ')
		_, err := f.Verifier.Verify(req, tampered, validSecrets)
		if !errors.Is(err, source.ErrInvalidSignature) {
			t.Fatalf("tampered body err = %v, want source.ErrInvalidSignature", err)
		}
		assertNotSkip(t, err)
	})

	t.Run("empty_secret_returns_ErrSecretNotConfigured", func(t *testing.T) {
		req, body := f.NewValidRequest(t)
		emptySecrets := source.SecretFunc(func(context.Context) (string, error) {
			return "", nil
		})
		_, err := f.Verifier.Verify(req, body, emptySecrets)
		if !errors.Is(err, source.ErrSecretNotConfigured) {
			t.Fatalf("empty secret err = %v, want source.ErrSecretNotConfigured", err)
		}
		assertNotSkip(t, err)
	})

	t.Run("nil_secret_source_returns_ErrSecretNotConfigured", func(t *testing.T) {
		req, body := f.NewValidRequest(t)
		_, err := f.Verifier.Verify(req, body, nil)
		if !errors.Is(err, source.ErrSecretNotConfigured) {
			t.Fatalf("nil SecretSource err = %v, want source.ErrSecretNotConfigured", err)
		}
		assertNotSkip(t, err)
	})

	t.Run("empty_headers_and_body_no_panic_and_fails_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body []byte
		}{
			{"nil_body", nil},
			{"empty_body", []byte{}},
			{"json_body", []byte(`{}`)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/test", bytes.NewReader(tc.body))
				_, err := f.Verifier.Verify(req, tc.body, validSecrets)
				if !errors.Is(err, source.ErrInvalidSignature) {
					t.Fatalf("empty headers (%s) err = %v, want source.ErrInvalidSignature", tc.name, err)
				}
				assertNotSkip(t, err)
			})
		}
	})

	t.Run("nil_request_no_panic_and_fails_closed", func(t *testing.T) {
		_, err := f.Verifier.Verify(nil, nil, validSecrets)
		assertClassifiedClientError(t, err)
	})

	if f.CorruptPostAuthHeaders != nil {
		t.Run("malformed_post_auth_headers_returns_classified_error", func(t *testing.T) {
			req, body := f.NewValidRequest(t)
			f.CorruptPostAuthHeaders(req)
			_, err := f.Verifier.Verify(req, body, validSecrets)
			assertClassifiedClientError(t, err)
		})
	}
}
