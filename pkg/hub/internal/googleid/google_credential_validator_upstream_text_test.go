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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// googleValidatorAnswering returns a validator whose every upstream call is
// answered with status and body.
func googleValidatorAnswering(status int, body string) *HTTPGoogleCredentialValidator {
	client := &http.Client{Transport: gidRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return gidHTTPJSONResponse(status, body), nil
	})}
	return NewGoogleCredentialValidator(client).(*HTTPGoogleCredentialValidator)
}

// A tokeninfo or userinfo answer that fails to decode carries the upstream
// value in its error only as upstreamText renders it. The flexible decoders
// quote the raw value in their error; a JSON string may carry raw bidi
// runes and any length. External bearer auth logs the error and answers
// fixed text (auth_external_bearer.go).
func TestGoogleValidatorDecodeErrorRendered(t *testing.T) {
	ctx := context.Background()
	// JSON forbids raw control characters in a string, so the planted value
	// carries the marker, a raw bidi override and the padding.
	value := gidUpstreamMarker + "\u202e" + strings.Repeat("A", 8000)
	tests := []struct {
		name string
		body string
		call func(v *HTTPGoogleCredentialValidator) error
	}{
		{name: "tokeninfo", body: `{"expires_in":"` + value + `"}`, call: func(v *HTTPGoogleCredentialValidator) error {
			_, err := v.getTokenInfo(ctx, "token")
			return err
		}},
		{name: "userinfo", body: `{"email_verified":"` + value + `"}`, call: func(v *HTTPGoogleCredentialValidator) error {
			_, err := v.getUserInfo(ctx, "token")
			return err
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call(googleValidatorAnswering(http.StatusOK, tc.body))
			if !errors.Is(err, ErrGoogleUpstreamError) {
				t.Fatalf("err = %v, want ErrGoogleUpstreamError", err)
			}
			gidAssertUpstreamTextRendered(t, err.Error())
		})
	}
}

// The body-level error field of a 200 tokeninfo answer is rendered too, and
// stays a credential verdict.
func TestGoogleValidatorTokenInfoErrorFieldRendered(t *testing.T) {
	body, err := json.Marshal(map[string]string{"error_description": gidUpstreamMarkerBody})
	if err != nil {
		t.Fatal(err)
	}
	_, err = googleValidatorAnswering(http.StatusOK, string(body)).getTokenInfo(context.Background(), "token")
	if !errors.Is(err, ErrGoogleInvalidCredential) {
		t.Fatalf("err = %v, want ErrGoogleInvalidCredential", err)
	}
	gidAssertUpstreamTextRendered(t, err.Error())
}

// A JWKS answer that fails to decode carries the upstream value in its error
// only as upstreamText renders it. The JWK decoder quotes an unsupported EC
// "crv" value in its error, so the planted value goes there.
func TestGoogleJWKSDecodeErrorRendered(t *testing.T) {
	crv := gidUpstreamMarker + string(rune(0x202e)) + strings.Repeat("A", 8000)
	body, err := json.Marshal(map[string]any{"keys": []map[string]string{{"kty": "EC", "crv": crv}}})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: gidRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return gidHTTPJSONResponse(http.StatusOK, string(body)), nil
	})}
	c := newGoogleJWKSCache(client)
	c.mu.Lock()
	_, err = c.fetchLocked(context.Background())
	c.mu.Unlock()
	if err == nil {
		t.Fatal("fetchLocked: want a decode error")
	}
	if !strings.Contains(err.Error(), "JWKS decode failed") {
		t.Fatalf("err = %v, want a JWKS decode error", err)
	}
	gidAssertUpstreamTextRendered(t, err.Error())
}
