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

package store

import (
	"context"
	"time"
)

// AvatarPack is a persisted, validated portable avatar family pack or
// template-bundled single portrait installed in the Hub.
type AvatarPack struct {
	ID             string    `json:"id"`
	PackID         string    `json:"packId"`
	ContentVersion string    `json:"contentVersion"`
	FormatVersion  int       `json:"formatVersion"`
	Kind           string    `json:"kind"`
	DisplayName    string    `json:"displayName"`
	Author         string    `json:"author,omitempty"`
	License        string    `json:"license,omitempty"`
	Description    string    `json:"description,omitempty"`
	ContentHash    string    `json:"contentHash"`
	ManifestJSON   string    `json:"manifestJson"`
	CreatedBy      string    `json:"createdBy,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// AvatarPackStore defines persistence operations for installed portable avatar
// packs and template portraits.
type AvatarPackStore interface {
	// ListAvatarPacks returns all installed avatar packs ordered by
	// (pack_id ASC, created_at ASC, id ASC).
	ListAvatarPacks(ctx context.Context) ([]*AvatarPack, error)

	// GetAvatarPack returns the installed pack for (packID, contentVersion),
	// or ErrNotFound if absent.
	GetAvatarPack(ctx context.Context, packID, contentVersion string) (*AvatarPack, error)

	// CreateAvatarPack atomically inserts a new installed avatar pack row.
	// Returns ErrAlreadyExists when UNIQUE(pack_id, content_version) is violated.
	CreateAvatarPack(ctx context.Context, pack *AvatarPack) error

	// DeleteAvatarPack removes the installed pack for (packID, contentVersion).
	// Returns ErrNotFound if no matching row exists.
	DeleteAvatarPack(ctx context.Context, packID, contentVersion string) error
}
