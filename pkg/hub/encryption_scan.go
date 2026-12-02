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
	"errors"
	"fmt"
	"slices"

	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/secret/secretenvelope"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// The authenticating payload scan (ptone/scion#1530 §6, §7): one paginated
// pass over every stored secret row and then every pending secret row
// (a pending row's value ref split by store.PendingValuePayload), shared by the startup audit, key
// status and `scion server keys verify`. Every row that holds a local
// payload is decrypted and authenticated, and infrastructure backups are
// structurally validated; a row's format and key ID come from the key
// that actually authenticated it, never from its envelope label.
//
// Row classes:
//   - Reference-only (empty value, non-empty SecretRef): the payload lives
//     in a secret backend. It is skipped before any decrypt.
//   - Empty value AND empty SecretRef: not reference-only, so it is
//     decrypted like every other row. It parses as plaintext, so a managed
//     (keyring file) cipher reports it unreadable (plaintext_not_admitted)
//     and a legacy cipher reads it as plaintext; verify fails it either
//     way (it is not v2). The scan flags it (ScanClass.EmptyNoRef) so the
//     audit can count it. Remedies: re-encrypt the empty value under an
//     allowed v2 key, give the row a backend reference, or delete it.
//   - Every other row: decrypted with the cipher's ring.

// payloadDecrypter is the one cipher capability the scan uses
// (*secret.ValueCipher).
type payloadDecrypter interface {
	DecryptAuthenticated(stored string) (string, secret.Authentication, error)
}

// ScanClass classifies one scanned row. It holds no payload.
type ScanClass struct {
	// ReferenceOnly: an empty value with a backend reference; never
	// decrypted, and Format, KID and Failure are empty.
	ReferenceOnly bool
	// EmptyNoRef: an empty value with no backend reference (decrypted as
	// plaintext like any other row).
	EmptyNoRef bool
	// Format ("plaintext", "v1", "v2") and KID (encrypted formats only)
	// of the key that authenticated the row; both empty when it failed.
	Format string
	KID    string
	// Failure is "" for a readable row, else its classification
	// (secret.DecryptFailureKind, or auditKindInvalidPayload for a
	// readable infrastructure backup that does not validate).
	Failure string
}

// Readable reports whether the row was decrypted, authenticated and,
// for an infrastructure backup, validated.
func (c ScanClass) Readable() bool { return !c.ReferenceOnly && c.Failure == "" }

// ScanRow is one scanned row: identity and classification only.
type ScanRow struct {
	ID      string
	Key     string
	Scope   string
	ScopeID string
	Version int
	// Pending is set for a pending secret row (ID is the pending ID).
	Pending bool
	Class   ScanClass
}

// payloadScanStore is the store capability the scan uses.
type payloadScanStore interface {
	ScanSecretPayloads(ctx context.Context, afterID string, limit int) ([]store.SecretPayload, error)
	ScanPendingSecretPayloads(ctx context.Context, afterID string, limit int) ([]store.SecretPayload, error)
}

// classifyPayload decrypts and authenticates p with d, unless it is
// reference-only, and validates an infrastructure backup's payload.
func classifyPayload(d payloadDecrypter, p store.SecretPayload) ScanClass {
	if p.EncryptedValue == "" && p.SecretRef != "" {
		return ScanClass{ReferenceOnly: true}
	}
	c := ScanClass{EmptyNoRef: p.EncryptedValue == ""}
	plain, auth, err := d.DecryptAuthenticated(p.EncryptedValue)
	if err != nil {
		c.Failure = secret.DecryptFailureKind(err)
		return c
	}
	if v, ok := infraPayloadValidators[p.Key]; ok && p.Scope == store.ScopeHub && v(plain) != nil {
		c.Failure = auditKindInvalidPayload
		return c
	}
	c.Format = auth.Format.String()
	if auth.Format != secretenvelope.FormatPlaintext {
		c.KID = auth.KID
	}
	return c
}

// scanSecretPayloads visits every stored secret row and then every pending
// secret row, classified with d, each in ascending ID order, reading pages
// of store.MaxSecretPayloadScan rows. It returns the number of rows
// visited. A store error, a page out of order, or an error from visit
// stops the scan and is returned.
func scanSecretPayloads(ctx context.Context, st payloadScanStore, d payloadDecrypter, visit func(ScanRow) error) (int, error) {
	n, err := scanPayloadPages(ctx, st, false, d, visit)
	if err != nil {
		return n, err
	}
	m, err := scanPayloadPages(ctx, st, true, d, visit)
	return n + m, err
}

// scanPayloadPages visits every stored secret row, or with pending every
// pending secret row, page by page.
func scanPayloadPages(ctx context.Context, st payloadScanStore, pending bool, d payloadDecrypter, visit func(ScanRow) error) (int, error) {
	what := "stored secret payloads"
	if pending {
		what = "pending secret payloads"
	}
	n := 0
	after := ""
	for {
		var page []store.SecretPayload
		var err error
		if pending {
			page, err = st.ScanPendingSecretPayloads(ctx, after, store.MaxSecretPayloadScan)
		} else {
			page, err = st.ScanSecretPayloads(ctx, after, store.MaxSecretPayloadScan)
		}
		if err != nil {
			return n, fmt.Errorf("scanning %s: %w", what, err)
		}
		for _, p := range page {
			if p.ID <= after {
				return n, fmt.Errorf("scanning %s: the store returned rows out of ID order", what)
			}
			after = p.ID
			n++
			row := ScanRow{ID: p.ID, Key: p.Key, Scope: p.Scope, ScopeID: p.ScopeID, Version: p.Version, Pending: pending, Class: classifyPayload(d, p)}
			if err := visit(row); err != nil {
				return n, err
			}
		}
		if len(page) < store.MaxSecretPayloadScan {
			return n, nil
		}
	}
}

// Verify allowed-set sources: where EncryptionVerifyReport's allowed
// writer key IDs come from.
const (
	// VerifyAllowedFromPolicy: the database encryption policy's
	// allowed_write_kids.
	VerifyAllowedFromPolicy = "policy"
	// VerifyAllowedFromKeyring: no policy; the keyring file's writer key,
	// which writes enc:v2:. Not reachable in this release, whose keyring
	// check refuses write_format v2; kept for when that refusal is lifted.
	VerifyAllowedFromKeyring = "keyring"
	// VerifyAllowedNone: no policy, and no keyring file writing enc:v2:
	// (legacy mode, or write_format v1): no row can pass.
	VerifyAllowedNone = "none"
)

// Verify failure reasons for rows that are readable but do not pass.
// Unreadable rows carry their ScanClass.Failure.
const (
	verifyReasonPlaintext     = "plaintext"
	verifyReasonV1            = "v1"
	verifyReasonKIDNotAllowed = "v2_kid_not_allowed"
)

// EncryptionVerifyReport is the result of VerifyEncryption: aggregate
// counts only. Individual record failures (identities, never payloads) are
// streamed to VerifyEncryption's onFailure callback as they are found
// rather than held in memory.
type EncryptionVerifyReport struct {
	// OK is true when every row that holds a local payload authenticates
	// in enc:v2: under an allowed writer key ID.
	OK               bool     `json:"ok"`
	AllowedWriteKIDs []string `json:"allowed_write_kids"`
	// AllowedSource is VerifyAllowedFromPolicy, VerifyAllowedFromKeyring
	// or VerifyAllowedNone.
	AllowedSource string `json:"allowed_source"`
	Scanned       int    `json:"scanned"`
	// ReferenceOnly rows hold no local payload; they pass and are never
	// decrypted.
	ReferenceOnly int `json:"reference_only"`
	// EmptyNoRef counts rows with an empty value and no reference (they
	// fail: an empty value is plaintext, not v2).
	EmptyNoRef int `json:"empty_no_ref"`
	Passed     int `json:"passed"`
	Failed     int `json:"failed"`
	// FailedByReason counts failures by reason: a decrypt failure kind,
	// invalid_payload, plaintext, v1 or v2_kid_not_allowed.
	FailedByReason map[string]int `json:"failed_by_reason"`
}

// VerifyFailure identifies one record that failed verification: identity
// and reason, never a payload.
type VerifyFailure struct {
	ID      string `json:"id"`
	Key     string `json:"key"`
	Scope   string `json:"scope"`
	ScopeID string `json:"scope_id"`
	// Pending is set for a pending secret (ID is the pending ID).
	Pending bool   `json:"pending,omitempty"`
	Reason  string `json:"reason"`
}

// VerifyEncryption runs the authenticating scan with c and checks that
// every row holding a local payload authenticates in enc:v2: under an
// allowed writer key ID. The allowed set is the database encryption
// policy's allowed_write_kids when a policy exists; otherwise c's writer
// key when c is a managed (keyring file) cipher writing enc:v2:; otherwise
// empty, so every payload row fails. It is read-only and takes no policy
// lock: the result is a point-in-time check, not a fence against
// concurrent writes.
//
// When onFailure is non-nil, it is called for each failing record as it is
// found — stored secret failures in ascending ID order, followed by pending
// secret failures in ascending ID order — so callers can stream failures
// without holding them in memory. A store error or an error returned by
// onFailure stops the scan and is returned; otherwise record failures are
// counted in the report.
func VerifyEncryption(ctx context.Context, st store.Store, c *secret.ValueCipher, onFailure func(VerifyFailure) error) (EncryptionVerifyReport, error) {
	r := EncryptionVerifyReport{FailedByReason: map[string]int{}, AllowedWriteKIDs: []string{}, AllowedSource: VerifyAllowedNone}
	p, err := st.GetEncryptionPolicy(ctx)
	switch {
	case err == nil:
		r.AllowedSource = VerifyAllowedFromPolicy
		r.AllowedWriteKIDs = nonNil(slices.Clone(p.AllowedWriteKIDs))
	case errors.Is(err, store.ErrNotFound):
		if c.Managed() && c.WriteFormat() == keyring.WriteV2 {
			r.AllowedSource = VerifyAllowedFromKeyring
			r.AllowedWriteKIDs = []string{c.WriterID()}
		}
	default:
		return EncryptionVerifyReport{}, fmt.Errorf("reading the database encryption policy: %w", err)
	}
	n, err := scanSecretPayloads(ctx, st, c, func(row ScanRow) error {
		if row.Class.ReferenceOnly {
			r.ReferenceOnly++
			r.Passed++
			return nil
		}
		if row.Class.EmptyNoRef {
			r.EmptyNoRef++
		}
		reason := verifyReason(row.Class, r.AllowedWriteKIDs)
		if reason == "" {
			r.Passed++
			return nil
		}
		r.Failed++
		r.FailedByReason[reason]++
		if onFailure != nil {
			if err := onFailure(VerifyFailure{ID: row.ID, Key: row.Key, Scope: row.Scope, ScopeID: row.ScopeID, Pending: row.Pending, Reason: reason}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return EncryptionVerifyReport{}, err
	}
	r.Scanned = n
	r.OK = r.Failed == 0 && r.Passed == r.Scanned
	return r, nil
}

// verifyReason is "" when a non-reference-only row passes verification,
// else why it fails.
func verifyReason(c ScanClass, allowed []string) string {
	switch {
	case c.Failure != "":
		return c.Failure
	case c.Format == secretenvelope.FormatPlaintext.String():
		return verifyReasonPlaintext
	case c.Format == secretenvelope.FormatV1.String():
		return verifyReasonV1
	case c.Format == secretenvelope.FormatV2.String() && c.KID != "" && slices.Contains(allowed, c.KID):
		return ""
	default:
		return verifyReasonKIDNotAllowed
	}
}
