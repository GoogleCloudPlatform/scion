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

package jira

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func signBody(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestVerifySignature(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"webhookEvent":"jira:issue_created","timestamp":1780315200000}`)
	currentSecret := "current-webhook-secret-32-bytes!!"
	previousSecret := "previous-webhook-secret-32-bytes!"

	validCurrent := signBody(body, currentSecret)
	validPrevious := signBody(body, previousSecret)
	wrongSig := signBody(body, "completely-different-secret")

	t.Run("valid current secret", func(t *testing.T) {
		err := VerifySignature(body, validCurrent, SecretSet{Current: currentSecret}, now)
		require.NoError(t, err)
	})

	t.Run("missing secret config fails closed", func(t *testing.T) {
		err := VerifySignature(body, validCurrent, SecretSet{}, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrSecretNotConfigured))
		assert.True(t, errors.Is(err, source.ErrSecretNotConfigured))
	})

	t.Run("missing signature", func(t *testing.T) {
		err := VerifySignature(body, "", SecretSet{Current: currentSecret}, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrMissingSignature))
		assert.True(t, errors.Is(err, source.ErrInvalidSignature))
		assert.Equal(t, source.SignatureFailureReasonPrecheck, source.SignatureFailureReason(err))
		assert.NotContains(t, err.Error(), currentSecret)
	})

	t.Run("malformed signatures", func(t *testing.T) {
		malformed := []string{
			"sha1=" + strings.Repeat("a", 40),
			"sha256=" + strings.Repeat("a", 63),
			"sha256=" + strings.Repeat("a", 65),
			"sha256=" + strings.Repeat("A", 64), // uppercase rejected
			"sha256=" + strings.Repeat("g", 64), // non-hex
			strings.Repeat("a", 64),             // missing prefix
			"sha256=",
		}
		for _, sig := range malformed {
			err := VerifySignature(body, sig, SecretSet{Current: currentSecret}, now)
			require.Error(t, err, "signature %q should fail", sig)
			assert.True(t, errors.Is(err, ErrMalformedSignature), "signature %q should be ErrMalformedSignature, got %v", sig, err)
			assert.True(t, errors.Is(err, source.ErrInvalidSignature))
			assert.Equal(t, source.SignatureFailureReasonPrecheck, source.SignatureFailureReason(err))
			assert.NotContains(t, err.Error(), sig)
		}
	})

	t.Run("signature mismatch", func(t *testing.T) {
		err := VerifySignature(body, wrongSig, SecretSet{Current: currentSecret}, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrSignatureMismatch))
		assert.True(t, errors.Is(err, source.ErrInvalidSignature))
		assert.Equal(t, source.SignatureFailureReasonMismatch, source.SignatureFailureReason(err))
		assert.NotContains(t, err.Error(), wrongSig)
		assert.NotContains(t, err.Error(), currentSecret)
	})

	t.Run("rotation previous secret valid before expiry", func(t *testing.T) {
		set := SecretSet{
			Current:           currentSecret,
			Previous:          previousSecret,
			PreviousExpiresAt: now.Add(time.Second),
		}
		require.NoError(t, VerifySignature(body, validPrevious, set, now))
		require.NoError(t, VerifySignature(body, validCurrent, set, now))
	})

	t.Run("rotation previous secret rejected at exact expiry and after", func(t *testing.T) {
		setAt := SecretSet{
			Current:           currentSecret,
			Previous:          previousSecret,
			PreviousExpiresAt: now,
		}
		err := VerifySignature(body, validPrevious, setAt, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrSignatureMismatch))

		setPast := SecretSet{
			Current:           currentSecret,
			Previous:          previousSecret,
			PreviousExpiresAt: now.Add(-time.Millisecond),
		}
		err = VerifySignature(body, validPrevious, setPast, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrSignatureMismatch))
	})

	t.Run("rotation previous secret with zero expiry fails closed", func(t *testing.T) {
		set := SecretSet{
			Current:  currentSecret,
			Previous: previousSecret,
		}
		err := VerifySignature(body, validPrevious, set, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrSignatureMismatch))
	})
}

func TestVerifyRequestAndWireVerifier(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"webhookEvent":"jira:issue_created","timestamp":1780315200000}`)
	secret := "test-jira-secret"
	prevSecret := "old-jira-secret"

	newReq := func(sig, id, retry string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", nil)
		if sig != "" {
			r.Header.Set(HeaderSignature, sig)
		}
		if id != "" {
			r.Header.Set(HeaderWebhookIdentifier, id)
		}
		if retry != "" {
			r.Header.Set(HeaderWebhookRetry, retry)
		}
		r.Header.Set("User-Agent", "Atlassian Webhook HTTP Client")
		return r
	}

	t.Run("valid request extracts lowercased id, raw id, retry, and strips signature header", func(t *testing.T) {
		r := newReq(signBody(body, secret), "ABCD-1234-EFGH", "2")
		d, err := VerifyRequest(r, body, SecretSet{Current: secret}, now)
		require.NoError(t, err)
		assert.Equal(t, "abcd-1234-efgh", d.ID)
		assert.Equal(t, "ABCD-1234-EFGH", d.RawID)
		assert.Equal(t, now, d.ReceivedAt)
		assert.Equal(t, "ABCD-1234-EFGH", d.Headers[HeaderWebhookIdentifier])
		assert.Equal(t, "2", d.Headers[HeaderWebhookRetry])
		assert.Equal(t, "Atlassian Webhook HTTP Client", d.Headers["User-Agent"])
		_, hasSig := d.Headers[HeaderSignature]
		assert.False(t, hasSig, "X-Hub-Signature must never be propagated into Delivery.Headers")
	})

	t.Run("github header name X-Hub-Signature-256 is not accepted", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", nil)
		r.Header.Set("X-Hub-Signature-256", signBody(body, secret))
		r.Header.Set(HeaderWebhookIdentifier, "delivery-1")
		_, err := VerifyRequest(r, body, SecretSet{Current: secret}, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrMissingSignature))
	})

	t.Run("duplicate X-Hub-Signature header is malformed", func(t *testing.T) {
		r := newReq(signBody(body, secret), "delivery-1", "")
		r.Header.Add(HeaderSignature, signBody(body, secret))
		_, err := VerifyRequest(r, body, SecretSet{Current: secret}, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrMalformedSignature))
	})

	t.Run("missing or blank X-Atlassian-Webhook-Identifier returns error", func(t *testing.T) {
		rMissing := newReq(signBody(body, secret), "", "")
		_, err := VerifyRequest(rMissing, body, SecretSet{Current: secret}, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrMissingWebhookIdentifier))
		assert.True(t, errors.Is(err, source.ErrInvalidDeliveryID))

		rBlank := newReq(signBody(body, secret), "   ", "")
		_, err = VerifyRequest(rBlank, body, SecretSet{Current: secret}, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrMissingWebhookIdentifier))

		rDup := newReq(signBody(body, secret), "id-1", "")
		rDup.Header.Add(HeaderWebhookIdentifier, "id-2")
		_, err = VerifyRequest(rDup, body, SecretSet{Current: secret}, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrMissingWebhookIdentifier))
	})

	t.Run("oversized or non-printable X-Atlassian-Webhook-Identifier returns ErrInvalidDeliveryID", func(t *testing.T) {
		rTooLong := newReq(signBody(body, secret), strings.Repeat("a", MaxDeliveryBytes+1), "")
		_, err := VerifyRequest(rTooLong, body, SecretSet{Current: secret}, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrInvalidDeliveryID))
		assert.True(t, errors.Is(err, source.ErrInvalidDeliveryID))

		rWithSpace := newReq(signBody(body, secret), "id with space", "")
		_, err = VerifyRequest(rWithSpace, body, SecretSet{Current: secret}, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrInvalidDeliveryID))

		rExact := newReq(signBody(body, secret), strings.Repeat("a", MaxDeliveryBytes), "")
		d, err := VerifyRequest(rExact, body, SecretSet{Current: secret}, now)
		require.NoError(t, err)
		assert.Len(t, d.ID, MaxDeliveryBytes)
	})

	t.Run("nil request returns ErrInvalidWebhookHeaders", func(t *testing.T) {
		_, err := VerifyRequest(nil, body, SecretSet{Current: secret}, now)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrInvalidWebhookHeaders))
	})

	t.Run("WireVerifier with source.SecretSource", func(t *testing.T) {
		v := &WireVerifier{Now: func() time.Time { return now }}
		r := newReq(signBody(body, secret), "DELIV-99", "")
		d, err := v.Verify(r, body, source.SecretFunc(func(context.Context) (string, error) {
			return secret, nil
		}))
		require.NoError(t, err)
		assert.Equal(t, "deliv-99", d.ID)
		assert.Equal(t, "jira:deliv-99", v.DedupKey(d, body))
	})

	t.Run("WireVerifier with SecretsFn rotation", func(t *testing.T) {
		v := &WireVerifier{
			SecretsFn: func(context.Context) (SecretSet, error) {
				return SecretSet{
					Current:           secret,
					Previous:          prevSecret,
					PreviousExpiresAt: now.Add(time.Hour),
				}, nil
			},
			Now: func() time.Time { return now },
		}
		r := newReq(signBody(body, prevSecret), "DELIV-ROT", "1")
		d, err := v.Verify(r, body, nil)
		require.NoError(t, err)
		assert.Equal(t, "deliv-rot", d.ID)
	})

	t.Run("DedupKey fallback when delivery ID is empty", func(t *testing.T) {
		v := &WireVerifier{}
		key := v.DedupKey(source.Delivery{}, body)
		assert.True(t, strings.HasPrefix(key, "jira:sha256:"))
		assert.Equal(t, len("jira:sha256:")+64, len(key))
	})
}

func TestWireVerifier_PrechecksSignatureHeaderBeforeSecretLoad(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"webhookEvent":"jira:issue_created","timestamp":1780315200000}`)
	secretVal := "test-jira-secret"
	validSig := signBody(body, secretVal)

	cases := []struct {
		name      string
		headers   []string
		wantErr   error
		wantCalls int
	}{
		{
			name:      "missing header",
			headers:   nil,
			wantErr:   ErrMissingSignature,
			wantCalls: 0,
		},
		{
			name:      "empty header",
			headers:   []string{""},
			wantErr:   ErrMissingSignature,
			wantCalls: 0,
		},
		{
			name:      "duplicate header",
			headers:   []string{validSig, validSig},
			wantErr:   ErrMalformedSignature,
			wantCalls: 0,
		},
		{
			name:      "wrong prefix",
			headers:   []string{"sha1=" + strings.Repeat("a", 40)},
			wantErr:   ErrMalformedSignature,
			wantCalls: 0,
		},
		{
			name:      "uppercase hex",
			headers:   []string{"sha256=" + strings.Repeat("A", 64)},
			wantErr:   ErrMalformedSignature,
			wantCalls: 0,
		},
		{
			name:      "short hex",
			headers:   []string{"sha256=" + strings.Repeat("a", 63)},
			wantErr:   ErrMalformedSignature,
			wantCalls: 0,
		},
	}

	for _, tc := range cases {
		t.Run("SecretsFn/"+tc.name, func(t *testing.T) {
			calls := 0
			v := &WireVerifier{
				SecretsFn: func(context.Context) (SecretSet, error) {
					calls++
					return SecretSet{Current: secretVal}, nil
				},
				Now: func() time.Time { return now },
			}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", nil)
			r.Header.Set(HeaderWebhookIdentifier, "deliv-precheck")
			for _, h := range tc.headers {
				r.Header.Add(HeaderSignature, h)
			}
			_, err := v.Verify(r, body, nil)
			require.Error(t, err)
			assert.True(t, errors.Is(err, tc.wantErr), "got %v, want %v", err, tc.wantErr)
			assert.True(t, errors.Is(err, source.ErrInvalidSignature))
			assert.Equal(t, source.SignatureFailureReasonPrecheck, source.SignatureFailureReason(err))
			assert.Equal(t, tc.wantCalls, calls, "SecretsFn must not be called when signature header fails precheck")
		})

		t.Run("SecretSource/"+tc.name, func(t *testing.T) {
			calls := 0
			v := &WireVerifier{Now: func() time.Time { return now }}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/jira", nil)
			r.Header.Set(HeaderWebhookIdentifier, "deliv-precheck")
			for _, h := range tc.headers {
				r.Header.Add(HeaderSignature, h)
			}
			_, err := v.Verify(r, body, source.SecretFunc(func(context.Context) (string, error) {
				calls++
				return secretVal, nil
			}))
			require.Error(t, err)
			assert.True(t, errors.Is(err, tc.wantErr), "got %v, want %v", err, tc.wantErr)
			assert.True(t, errors.Is(err, source.ErrInvalidSignature))
			assert.Equal(t, source.SignatureFailureReasonPrecheck, source.SignatureFailureReason(err))
			assert.Equal(t, tc.wantCalls, calls, "SecretSource must not be called when signature header fails precheck")
		})
	}
}
