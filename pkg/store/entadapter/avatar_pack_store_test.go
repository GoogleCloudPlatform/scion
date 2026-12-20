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

package entadapter

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestAvatarPackStore_CRUDAndVersionUniqueness(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewAvatarPackStore(client)

	v1 := &store.AvatarPack{
		PackID:         "field-notes",
		ContentVersion: "1.0.0",
		FormatVersion:  1,
		Kind:           "family",
		DisplayName:    "Field Notes",
		Author:         "Scion",
		License:        "Apache-2.0",
		ContentHash:    "hash-v1",
		ManifestJSON:   `{"format_version":1,"pack_id":"field-notes","content_version":"1.0.0"}`,
		CreatedBy:      "admin-1",
	}
	require.NoError(t, s.CreateAvatarPack(ctx, v1))
	assert.NotEmpty(t, v1.ID)

	// Duplicate (pack_id, content_version) fails with ErrAlreadyExists.
	dup := *v1
	dup.ID = ""
	dup.ContentHash = "hash-conflict"
	assert.ErrorIs(t, s.CreateAvatarPack(ctx, &dup), store.ErrAlreadyExists)

	// Installing a newer content_version preserves v1 alongside v2.
	v2 := *v1
	v2.ID = ""
	v2.ContentVersion = "2.0.0"
	v2.ContentHash = "hash-v2"
	require.NoError(t, s.CreateAvatarPack(ctx, &v2))

	gotV1, err := s.GetAvatarPack(ctx, "field-notes", "1.0.0")
	require.NoError(t, err)
	assert.Equal(t, "hash-v1", gotV1.ContentHash)

	gotV2, err := s.GetAvatarPack(ctx, "field-notes", "2.0.0")
	require.NoError(t, err)
	assert.Equal(t, "hash-v2", gotV2.ContentHash)

	all, err := s.ListAvatarPacks(ctx)
	require.NoError(t, err)
	require.Len(t, all, 2)

	// Delete removes only the specified version.
	require.NoError(t, s.DeleteAvatarPack(ctx, "field-notes", "1.0.0"))
	assert.ErrorIs(t, s.DeleteAvatarPack(ctx, "field-notes", "1.0.0"), store.ErrNotFound)

	remaining, err := s.ListAvatarPacks(ctx)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	assert.Equal(t, "2.0.0", remaining[0].ContentVersion)
}
