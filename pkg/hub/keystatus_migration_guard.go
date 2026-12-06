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
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

// StoredValueMigrationGuard reports whether the configured encryption keyring
// would drop a reader key that stored values (or the database encryption
// policy) still need while the Hub's stored-value backend migration
// (secret-hub-id-migration) is not marked complete.
//
// It holds counts, non-secret key IDs, and migration status only — never key
// material, ciphertext, payloads, or secret record identifiers.
type StoredValueMigrationGuard struct {
	// Blocked is true when the stored-value backend migration is not marked
	// complete AND at least one stored value or required policy reader key
	// cannot be read with the configured encryption keyring.
	Blocked bool
	// MigrationStatus is the status of the secret-hub-id-migration
	// maintenance operation ("pending", "running", "failed", "completed",
	// "completed (pre-decode)" for a pre-decode row awaiting reopen, or
	// "not_found" when the row has not been seeded).
	MigrationStatus string
	// UnreadablePayloads is the count of stored secret payloads that failed
	// decryption because a needed reader key is absent or mismatched
	// (unknown_key_id, decrypt_failed, no_decryption_key).
	UnreadablePayloads int
	// UnreadableByKind breaks down UnreadablePayloads by failure kind.
	UnreadableByKind map[string]int
	// MissingPolicyReaderKIDs lists RequiredReadKIDs from the database
	// encryption policy that the configured encryption keyring lacks.
	MissingPolicyReaderKIDs []string
}

// Message returns a clear, operator-facing warning/refusal when Blocked is
// true, or "" otherwise. It never includes key material, ciphertext, payloads,
// or secret record identifiers.
func (g StoredValueMigrationGuard) Message() string {
	if !g.Blocked {
		return ""
	}
	var details []string
	if g.UnreadablePayloads > 0 {
		details = append(details, fmt.Sprintf("%d stored secret payload(s) cannot be decrypted (%s)",
			g.UnreadablePayloads, formatGuardKindCounts(g.UnreadableByKind)))
	}
	if len(g.MissingPolicyReaderKIDs) > 0 {
		details = append(details, fmt.Sprintf("database encryption policy requires reader key ID(s) %v missing from the keyring",
			g.MissingPolicyReaderKIDs))
	}
	return fmt.Sprintf("encryption keyring is missing reader key(s) still needed by stored values while stored-value backend migration %q is not complete (status: %s): %s; keep every reader key in the keyring until the migration is complete and verified",
		entadapter.SecretHubIDMigrationKey, g.MigrationStatus, strings.Join(details, "; "))
}

// isMissingReaderFailureKind reports whether a decryption failure kind
// indicates that a reader key needed by a stored encrypted payload is absent
// or mismatched in the configured encryption keyring.
func isMissingReaderFailureKind(kind string) bool {
	switch kind {
	case secret.FailureUnknownKeyID, secret.FailureDecrypt, secret.FailureNoDecryptionKey:
		return true
	default:
		return false
	}
}

// storedValueMigrationStatus reads the status of the Hub's stored-value
// backend migration (secret-hub-id-migration) from st. A missing row is
// reported as ("not_found", false, nil), and a completed row still carrying
// the pre-decode marker (awaiting SeedMaintenanceOperations on Hub startup)
// is reported as ("completed (pre-decode)", false, nil), so the guard fails
// closed until the decoding migration is explicitly marked completed.
func storedValueMigrationStatus(ctx context.Context, st store.MaintenanceStore) (status string, completed bool, err error) {
	op, err := st.GetMaintenanceOperation(ctx, entadapter.SecretHubIDMigrationKey)
	if errors.Is(err, store.ErrNotFound) {
		return "not_found", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("reading %s maintenance status: %w", entadapter.SecretHubIDMigrationKey, err)
	}
	if op == nil {
		return "not_found", false, nil
	}
	if op.Status == store.MaintenanceStatusCompleted && entadapter.IsPreDecodeSecretMigration(op) {
		return "completed (pre-decode)", false, nil
	}
	return op.Status, op.Status == store.MaintenanceStatusCompleted, nil
}

// CheckStoredValueMigrationReaderKeys checks whether the encryption keyring
// behind c would drop a reader key that stored secret payloads or the database
// encryption policy still need while the Hub's stored-value backend migration
// (secret-hub-id-migration) is not marked complete.
//
// It never writes to st and never returns key material or record identifiers.
func CheckStoredValueMigrationReaderKeys(ctx context.Context, st store.Store, c *secret.ValueCipher) (StoredValueMigrationGuard, error) {
	if st == nil {
		return StoredValueMigrationGuard{}, nil
	}
	if c == nil {
		return StoredValueMigrationGuard{}, errors.New("encryption cipher is required")
	}
	status, completed, err := storedValueMigrationStatus(ctx, st)
	if err != nil {
		return StoredValueMigrationGuard{}, err
	}
	if completed {
		return StoredValueMigrationGuard{MigrationStatus: status}, nil
	}
	var policy *KeyStatusPolicy
	if p, err := st.GetEncryptionPolicy(ctx); err == nil && p != nil {
		policy = &KeyStatusPolicy{RequiredReadKIDs: slices.Clone(p.RequiredReadKIDs)}
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return StoredValueMigrationGuard{}, fmt.Errorf("reading the database encryption policy: %w", err)
	}
	audit, err := runEncryptionAudit(ctx, st, c)
	if err != nil {
		return StoredValueMigrationGuard{}, err
	}
	unreadableByKind := make(map[string]int, len(audit.Unreadable))
	for _, rec := range audit.Unreadable {
		unreadableByKind[rec.Kind]++
	}
	return evaluateStoredValueMigrationGuard(status, unreadableByKind, policy, c.ReaderIDs()), nil
}

// CheckStoredValueMigrationFromReport evaluates the same reader-key guard as
// CheckStoredValueMigrationReaderKeys using an already-computed KeyStatusReport
// (avoiding a second full payload scan in `scion server keys status`).
// report.Audit.Ran must be true when st is non-nil.
func CheckStoredValueMigrationFromReport(ctx context.Context, st store.MaintenanceStore, c *secret.ValueCipher, report KeyStatusReport) (StoredValueMigrationGuard, error) {
	if st == nil {
		return StoredValueMigrationGuard{}, nil
	}
	if !report.Audit.Ran {
		return StoredValueMigrationGuard{}, errors.New("key status report has no encryption audit")
	}
	status, completed, err := storedValueMigrationStatus(ctx, st)
	if err != nil {
		return StoredValueMigrationGuard{}, err
	}
	if completed {
		return StoredValueMigrationGuard{MigrationStatus: status}, nil
	}
	var readerIDs []string
	if c != nil {
		readerIDs = c.ReaderIDs()
	}
	return evaluateStoredValueMigrationGuard(status, report.Audit.UnreadableByKind, report.Policy, readerIDs), nil
}

func evaluateStoredValueMigrationGuard(migrationStatus string, unreadableByKind map[string]int, policy *KeyStatusPolicy, readerIDs []string) StoredValueMigrationGuard {
	g := StoredValueMigrationGuard{
		MigrationStatus: migrationStatus,
	}
	for kind, count := range unreadableByKind {
		if count > 0 && isMissingReaderFailureKind(kind) {
			if g.UnreadableByKind == nil {
				g.UnreadableByKind = map[string]int{}
			}
			g.UnreadableByKind[kind] = count
			g.UnreadablePayloads += count
		}
	}
	if policy != nil {
		for _, id := range policy.RequiredReadKIDs {
			if !slices.Contains(readerIDs, id) {
				g.MissingPolicyReaderKIDs = append(g.MissingPolicyReaderKIDs, id)
			}
		}
	}
	g.Blocked = g.UnreadablePayloads > 0 || len(g.MissingPolicyReaderKIDs) > 0
	return g
}

func formatGuardKindCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}
