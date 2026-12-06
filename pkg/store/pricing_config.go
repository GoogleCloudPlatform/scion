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

// PricingOverride represents one Hub-managed operator pricing override row.
type PricingOverride struct {
	ID                         string     `json:"id"`
	ModelKey                   string     `json:"model_key"`
	Provider                   string     `json:"provider"`
	ServiceTier                string     `json:"service_tier"`
	ContextTierThresholdTokens int64      `json:"context_tier_threshold_tokens"`
	EffectiveFrom              time.Time  `json:"effective_from"`
	EffectiveTo                *time.Time `json:"effective_to,omitempty"`
	InputPer1M                 string     `json:"input_per_1m"`
	OutputPer1M                string     `json:"output_per_1m"`
	CacheReadPer1M             *string    `json:"cache_read_per_1m,omitempty"`
	CacheWrite5mPer1M          *string    `json:"cache_write_5m_per_1m,omitempty"`
	CacheWrite1hPer1M          *string    `json:"cache_write_1h_per_1m,omitempty"`
	SpeedMultiplier            *string    `json:"speed_multiplier,omitempty"`
	Priority                   int        `json:"priority"`
	PricingSource              string     `json:"pricing_source"`
	Notes                      string     `json:"notes,omitempty"`
	CreatedBy                  string     `json:"created_by,omitempty"`
	CreatedAt                  time.Time  `json:"created_at"`
	UpdatedAt                  time.Time  `json:"updated_at"`
}

// PricingAlias represents one Hub-managed operator model alias (alias -> model_key).
type PricingAlias struct {
	ID        string    `json:"id"`
	Alias     string    `json:"alias"`
	ModelKey  string    `json:"model_key"`
	Notes     string    `json:"notes,omitempty"`
	CreatedBy string    `json:"created_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// PricingConfigStore manages Hub pricing overrides, aliases, and the monotonic
// configuration revision counter (ptone/scion#9266).
type PricingConfigStore interface {
	// LockPricingConfig serializes pricing configuration writers at the start
	// of a mutating WithTx block before reading and validating the full
	// candidate set. Must be called inside WithTx (returns ErrInvalidInput
	// otherwise). On PostgreSQL it acquires transaction-scoped
	// LockPricingConfig; on SQLite it is a no-op because SQLite serializes
	// write transactions on its single-writer pool.
	LockPricingConfig(ctx context.Context) error

	// GetPricingConfigRevision returns the current monotonic pricing config
	// revision (0 when no mutations have occurred yet).
	GetPricingConfigRevision(ctx context.Context) (int64, error)

	// BumpPricingConfigRevision increments the monotonic pricing config
	// revision and returns the new value.
	BumpPricingConfigRevision(ctx context.Context) (int64, error)

	// ListPricingOverrides returns all operator pricing overrides in
	// deterministic order.
	ListPricingOverrides(ctx context.Context) ([]*PricingOverride, error)

	// GetPricingOverride returns a pricing override by ID, or ErrNotFound.
	GetPricingOverride(ctx context.Context, id string) (*PricingOverride, error)

	// CreatePricingOverride inserts a new operator pricing override and bumps
	// the pricing config revision.
	CreatePricingOverride(ctx context.Context, ov *PricingOverride) (*PricingOverride, error)

	// UpdatePricingOverrideIfMatch atomically updates a pricing override only
	// if its stored updated_at matches expectedUpdatedAt (to microsecond
	// precision), and bumps the pricing config revision. Returns ErrNotFound
	// when the row does not exist or ErrRevisionConflict on CAS mismatch.
	UpdatePricingOverrideIfMatch(ctx context.Context, ov *PricingOverride, expectedUpdatedAt time.Time) (*PricingOverride, error)

	// DeletePricingOverrideIfMatch atomically deletes a pricing override only
	// if its stored updated_at matches expectedUpdatedAt (to microsecond
	// precision), and bumps the pricing config revision. Returns ErrNotFound
	// when the row does not exist or ErrRevisionConflict on CAS mismatch.
	DeletePricingOverrideIfMatch(ctx context.Context, id string, expectedUpdatedAt time.Time) error

	// ListPricingAliases returns all operator pricing aliases in deterministic
	// order.
	ListPricingAliases(ctx context.Context) ([]*PricingAlias, error)

	// GetPricingAlias returns a pricing alias by ID, or ErrNotFound.
	GetPricingAlias(ctx context.Context, id string) (*PricingAlias, error)

	// CreatePricingAlias inserts a new operator pricing alias and bumps the
	// pricing config revision. Returns ErrAlreadyExists on duplicate alias.
	CreatePricingAlias(ctx context.Context, al *PricingAlias) (*PricingAlias, error)

	// UpdatePricingAliasIfMatch atomically updates a pricing alias only if its
	// stored updated_at matches expectedUpdatedAt (to microsecond precision),
	// and bumps the pricing config revision. Returns ErrNotFound when the row
	// does not exist, ErrRevisionConflict on CAS mismatch, or ErrAlreadyExists
	// on duplicate alias.
	UpdatePricingAliasIfMatch(ctx context.Context, al *PricingAlias, expectedUpdatedAt time.Time) (*PricingAlias, error)

	// DeletePricingAliasIfMatch atomically deletes a pricing alias only if its
	// stored updated_at matches expectedUpdatedAt (to microsecond precision),
	// and bumps the pricing config revision. Returns ErrNotFound when the row
	// does not exist or ErrRevisionConflict on CAS mismatch.
	DeletePricingAliasIfMatch(ctx context.Context, id string, expectedUpdatedAt time.Time) error

	// ReplacePricingConfig atomically replaces all operator pricing overrides
	// and aliases with the provided sets and bumps the pricing config revision
	// once. Rows with a non-zero CreatedAt preserve that timestamp (truncated to
	// microsecond precision); rows with a zero CreatedAt are stamped with the
	// current time. Must be called inside WithTx (returns ErrInvalidInput otherwise).
	ReplacePricingConfig(ctx context.Context, overrides []*PricingOverride, aliases []*PricingAlias) (int64, error)
}
