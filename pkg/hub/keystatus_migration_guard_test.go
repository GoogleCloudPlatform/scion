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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvaluateStoredValueMigrationGuard(t *testing.T) {
	t.Run("clean when no unreadable payloads and all policy readers present", func(t *testing.T) {
		g := evaluateStoredValueMigrationGuard(
			store.MaintenanceStatusPending,
			map[string]int{},
			&KeyStatusPolicy{RequiredReadKIDs: []string{"legacy", "k1"}},
			[]string{"legacy", "k1", "k2"},
		)
		assert.False(t, g.Blocked)
		assert.Empty(t, g.Message())
	})

	t.Run("ignores non-reader-key failure kinds", func(t *testing.T) {
		g := evaluateStoredValueMigrationGuard(
			store.MaintenanceStatusPending,
			map[string]int{
				secret.FailurePlaintextNotAdmitted: 2,
				secret.FailureMalformed:            1,
				secret.FailureUnknownVersion:       1,
				secret.FailureMissingKeyID:         1,
				auditKindInvalidPayload:            1,
			},
			nil,
			[]string{"legacy"},
		)
		assert.False(t, g.Blocked)
		assert.Equal(t, 0, g.UnreadablePayloads)
		assert.Empty(t, g.Message())
	})

	t.Run("blocks on missing reader key failure kinds", func(t *testing.T) {
		g := evaluateStoredValueMigrationGuard(
			store.MaintenanceStatusPending,
			map[string]int{
				secret.FailureUnknownKeyID:    2,
				secret.FailureDecrypt:         1,
				secret.FailureNoDecryptionKey: 3,
				secret.FailureMalformed:       4,
			},
			nil,
			[]string{"k2"},
		)
		assert.True(t, g.Blocked)
		assert.Equal(t, 6, g.UnreadablePayloads)
		assert.Equal(t, map[string]int{
			secret.FailureUnknownKeyID:    2,
			secret.FailureDecrypt:         1,
			secret.FailureNoDecryptionKey: 3,
		}, g.UnreadableByKind)
		msg := g.Message()
		assert.Contains(t, msg, entadapter.SecretHubIDMigrationKey)
		assert.Contains(t, msg, "status: pending")
		assert.Contains(t, msg, "6 stored secret payload(s)")
		assert.Contains(t, msg, "decrypt_failed=1, no_decryption_key=3, unknown_key_id=2")
		assert.Contains(t, msg, "keep every reader key")
	})

	t.Run("blocks when policy required reader key is missing", func(t *testing.T) {
		g := evaluateStoredValueMigrationGuard(
			store.MaintenanceStatusFailed,
			nil,
			&KeyStatusPolicy{RequiredReadKIDs: []string{"legacy", "k1"}},
			[]string{"k1"},
		)
		assert.True(t, g.Blocked)
		assert.Equal(t, []string{"legacy"}, g.MissingPolicyReaderKIDs)
		msg := g.Message()
		assert.Contains(t, msg, "status: failed")
		assert.Contains(t, msg, "missing from the keyring")
		assert.Contains(t, msg, "legacy")
	})
}

type stubMaintenanceStore struct {
	store.MaintenanceStore
	op  *store.MaintenanceOperation
	err error
}

func (s stubMaintenanceStore) GetMaintenanceOperation(_ context.Context, _ string) (*store.MaintenanceOperation, error) {
	return s.op, s.err
}

func TestStoredValueMigrationStatus(t *testing.T) {
	ctx := context.Background()

	t.Run("not found fails closed", func(t *testing.T) {
		status, completed, err := storedValueMigrationStatus(ctx, stubMaintenanceStore{err: store.ErrNotFound})
		require.NoError(t, err)
		assert.Equal(t, "not_found", status)
		assert.False(t, completed)
	})

	t.Run("nil operation without error fails closed as not_found", func(t *testing.T) {
		status, completed, err := storedValueMigrationStatus(ctx, stubMaintenanceStore{op: nil, err: nil})
		require.NoError(t, err)
		assert.Equal(t, "not_found", status)
		assert.False(t, completed)
	})

	t.Run("pre-decode completed row is treated as incomplete", func(t *testing.T) {
		status, completed, err := storedValueMigrationStatus(ctx, stubMaintenanceStore{
			op: &store.MaintenanceOperation{
				Key:         entadapter.SecretHubIDMigrationKey,
				Status:      store.MaintenanceStatusCompleted,
				Description: entadapter.SecretHubIDMigrationPreDecodeDescription,
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "completed (pre-decode)", status)
		assert.False(t, completed)
	})

	t.Run("post-decode completed row is complete", func(t *testing.T) {
		status, completed, err := storedValueMigrationStatus(ctx, stubMaintenanceStore{
			op: &store.MaintenanceOperation{
				Key:         entadapter.SecretHubIDMigrationKey,
				Status:      store.MaintenanceStatusCompleted,
				Description: "Migrates hub-scoped secrets and decodes values.",
			},
		})
		require.NoError(t, err)
		assert.Equal(t, store.MaintenanceStatusCompleted, status)
		assert.True(t, completed)
	})
}

func TestCheckStoredValueMigrationFromReport_RequiresAudit(t *testing.T) {
	_, err := CheckStoredValueMigrationFromReport(
		context.Background(),
		stubMaintenanceStore{
			op: &store.MaintenanceOperation{
				Key:    entadapter.SecretHubIDMigrationKey,
				Status: store.MaintenanceStatusPending,
			},
		},
		nil,
		KeyStatusReport{Audit: KeyStatusAudit{Ran: false}},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "audit")
}
