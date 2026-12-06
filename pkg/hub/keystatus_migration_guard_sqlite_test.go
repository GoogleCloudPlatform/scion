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

//go:build !no_sqlite

package hub

import (
	"context"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckStoredValueMigrationReaderKeys_NilPolicyWithoutError(t *testing.T) {
	st := &hubstorefakes.HookStore{
		Store: encStore(t),
		OnGetMaintenanceOperation: func(_ context.Context, _ string) (*store.MaintenanceOperation, error) {
			return &store.MaintenanceOperation{
				Key:    entadapter.SecretHubIDMigrationKey,
				Status: store.MaintenanceStatusPending,
			}, nil
		},
		OnGetEncryptionPolicy: func(_ context.Context) (*store.EncryptionPolicy, error) {
			return nil, nil
		},
	}

	g, err := CheckStoredValueMigrationReaderKeys(
		context.Background(),
		st,
		secret.NewLegacyValueCipher("test-only-migration-guard-secret"),
	)
	require.NoError(t, err)
	assert.False(t, g.Blocked)
	assert.Equal(t, store.MaintenanceStatusPending, g.MigrationStatus)
	assert.Empty(t, g.MissingPolicyReaderKIDs)
}
