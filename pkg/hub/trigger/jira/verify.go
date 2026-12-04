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
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

// Compile-time assertion that WireVerifier implements source.WireVerifier.
var _ source.WireVerifier = (*WireVerifier)(nil)

const signaturePrefix = "sha256="

// isValidSignatureFormat reports whether sig has the exact syntactic shape
// "sha256=<64 lowercase hex>" expected for Jira's X-Hub-Signature header.
func isValidSignatureFormat(sig string) bool {
	if len(sig) != len(signaturePrefix)+64 || !strings.HasPrefix(sig, signaturePrefix) {
		return false
	}
	for i := len(signaturePrefix); i < len(sig); i++ {
		c := sig[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// VerifySignature validates a Jira X-Hub-Signature value ("sha256=<hex>")
// against secrets.Current and, if that fails and secrets.Previous is set and
// not yet expired relative to now, against secrets.Previous.
//
// Errors are content-free and distinguish:
//   - ErrSecretNotConfigured: secrets.Current is empty
//   - ErrMissingSignature: signature is empty
//   - ErrMalformedSignature: signature does not match "sha256=<64 lowercase hex>"
//   - ErrSignatureMismatch: syntactically valid signature failed HMAC check
//
// When secrets.Previous is non-empty, it is accepted only if
// !secrets.PreviousExpiresAt.IsZero() && !now.IsZero() && now.Before(secrets.PreviousExpiresAt).
func VerifySignature(body []byte, signature string, secrets SecretSet, now time.Time) error {
	if secrets.Current == "" {
		return ErrSecretNotConfigured
	}
	if signature == "" {
		return &source.SignatureFailureError{
			Reason: source.SignatureFailureReasonPrecheck,
			Err:    ErrMissingSignature,
		}
	}
	if !isValidSignatureFormat(signature) {
		return &source.SignatureFailureError{
			Reason: source.SignatureFailureReasonPrecheck,
			Err:    ErrMalformedSignature,
		}
	}
	if source.VerifyHMACSHA256Hex(body, signature, signaturePrefix, secrets.Current) {
		return nil
	}
	if secrets.Previous != "" && !secrets.PreviousExpiresAt.IsZero() && !now.IsZero() && now.Before(secrets.PreviousExpiresAt) {
		if source.VerifyHMACSHA256Hex(body, signature, signaturePrefix, secrets.Previous) {
			return nil
		}
	}
	return &source.SignatureFailureError{
		Reason: source.SignatureFailureReasonMismatch,
		Err:    ErrSignatureMismatch,
	}
}

// validateSignatureHeader checks that r carries exactly one syntactically valid
// X-Hub-Signature header ("sha256=<64 lowercase hex>"). Errors wrap
// source.SignatureFailureError with SignatureFailureReasonPrecheck so callers
// can reject missing, duplicate, or malformed headers before loading secrets.
func validateSignatureHeader(r *http.Request) (string, error) {
	sigVals := r.Header.Values(HeaderSignature)
	switch len(sigVals) {
	case 0:
		return "", &source.SignatureFailureError{
			Reason: source.SignatureFailureReasonPrecheck,
			Err:    ErrMissingSignature,
		}
	case 1:
		if sigVals[0] == "" {
			return "", &source.SignatureFailureError{
				Reason: source.SignatureFailureReasonPrecheck,
				Err:    ErrMissingSignature,
			}
		}
		if !isValidSignatureFormat(sigVals[0]) {
			return "", &source.SignatureFailureError{
				Reason: source.SignatureFailureReasonPrecheck,
				Err:    ErrMalformedSignature,
			}
		}
		return sigVals[0], nil
	default:
		return "", &source.SignatureFailureError{
			Reason: source.SignatureFailureReasonPrecheck,
			Err:    ErrMalformedSignature,
		}
	}
}

// VerifyRequest authenticates a Jira Cloud webhook HTTP request against secrets
// at reference time now, and extracts X-Atlassian-Webhook-Identifier (required)
// and X-Atlassian-Webhook-Retry (optional) into a source.Delivery.
func VerifyRequest(r *http.Request, body []byte, secrets SecretSet, now time.Time) (source.Delivery, error) {
	if r == nil {
		return source.Delivery{}, ErrInvalidWebhookHeaders
	}
	if secrets.Current == "" {
		return source.Delivery{}, ErrSecretNotConfigured
	}

	sig, err := validateSignatureHeader(r)
	if err != nil {
		return source.Delivery{}, err
	}
	if err := VerifySignature(body, sig, secrets, now); err != nil {
		return source.Delivery{}, err
	}

	idVals := r.Header.Values(HeaderWebhookIdentifier)
	if len(idVals) != 1 {
		return source.Delivery{}, ErrMissingWebhookIdentifier
	}
	rawID := strings.TrimSpace(idVals[0])
	if rawID == "" {
		return source.Delivery{}, ErrMissingWebhookIdentifier
	}
	if !isValidDeliveryID(rawID) {
		return source.Delivery{}, ErrInvalidDeliveryID
	}

	return source.Delivery{
		ID:         strings.ToLower(rawID),
		RawID:      rawID,
		Headers:    FilterHeaders(r.Header),
		ReceivedAt: now.UTC(),
	}, nil
}

// WireVerifier implements source.WireVerifier for Jira Cloud admin webhooks.
//
// Because source.SecretSource only expresses a single signing secret and cannot
// represent Jira's current + previous-with-expiry rotation window, callers that
// support secret rotation should populate SecretsFn (or invoke VerifyRequest /
// VerifySignature directly). When SecretsFn is nil, Verify falls back to the
// single secret returned by the passed source.SecretSource.
type WireVerifier struct {
	// SecretsFn resolves the active SecretSet (current + optional previous with
	// expiry). When non-nil it takes precedence over the source.SecretSource
	// parameter passed to Verify.
	SecretsFn func(ctx context.Context) (SecretSet, error)
	// Now returns the reference time used for previous-secret expiry and
	// Delivery.ReceivedAt. When nil, time.Now is used.
	Now func() time.Time
}

// Verify authenticates r and body and returns the extracted delivery metadata.
// It validates X-Hub-Signature presence and syntax before loading secrets so
// requests with missing, duplicate, or malformed headers do not trigger secret
// lookups.
func (v *WireVerifier) Verify(r *http.Request, body []byte, secrets source.SecretSource) (source.Delivery, error) {
	if r == nil {
		return source.Delivery{}, ErrInvalidWebhookHeaders
	}
	if _, err := validateSignatureHeader(r); err != nil {
		return source.Delivery{}, err
	}

	var set SecretSet
	if v != nil && v.SecretsFn != nil {
		var err error
		set, err = v.SecretsFn(r.Context())
		if err != nil {
			return source.Delivery{}, err
		}
	} else {
		if secrets == nil {
			return source.Delivery{}, ErrSecretNotConfigured
		}
		cur, err := secrets.WebhookSecret(r.Context())
		if err != nil {
			return source.Delivery{}, err
		}
		set.Current = cur
	}

	nowFn := time.Now
	if v != nil && v.Now != nil {
		nowFn = v.Now
	}
	return VerifyRequest(r, body, set, nowFn().UTC())
}

// DedupKey returns the deterministic delivery-level deduplication key
// "jira:<lowercased-identifier>" (falling back to "jira:sha256:<body-hex>" if
// d.ID is empty).
func (v *WireVerifier) DedupKey(d source.Delivery, body []byte) string {
	if key := DedupKey(d.ID); key != "" {
		return key
	}
	sum := sha256.Sum256(body)
	return SourceKind + ":sha256:" + hex.EncodeToString(sum[:])
}
