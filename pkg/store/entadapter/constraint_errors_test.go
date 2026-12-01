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
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/migrate"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

// TestIsUniqueViolation_ClassifiesDriverErrors pins isUniqueViolation against
// real driver errors from the test backend (SQLite by default, Postgres under
// -tags integration with SCION_TEST_POSTGRES_URL): a duplicate primary key and
// a duplicate unique index are unique violations, a foreign-key violation is a
// constraint error but not a unique violation.
func TestIsUniqueViolation_ClassifiesDriverErrors(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)

	assert.False(t, isUniqueViolation(nil))
	assert.False(t, isUniqueViolation(errors.New("UNIQUE constraint failed: fake")),
		"a plain error that only looks like a unique violation must not match")

	newInstallation := func() *ent.GithubInstallationCreate {
		return client.GithubInstallation.Create().
			SetID(4242).
			SetAccountLogin("acme").
			SetAccountType("Organization").
			SetAppID(1).
			SetRepositories("[]").
			SetStatus(store.GitHubInstallationStatusActive)
	}
	require.NoError(t, newInstallation().Exec(ctx))
	err := newInstallation().Exec(ctx)
	require.Error(t, err)
	assert.True(t, ent.IsConstraintError(err), "duplicate primary key: want a constraint error, got %v", err)
	assert.True(t, isUniqueViolation(err), "duplicate primary key must be a unique violation: %v", err)

	projectID := uuid.New()
	keys := client.AgentIdentityKey
	require.NoError(t, keys.Create().SetProjectID(projectID).SetKey("k").SetAgentID(uuid.New()).Exec(ctx))
	err = keys.Create().SetProjectID(projectID).SetKey("k").SetAgentID(uuid.New()).Exec(ctx)
	require.Error(t, err)
	assert.True(t, isUniqueViolation(err), "duplicate unique index must be a unique violation: %v", err)

	err = client.GroupMembership.Create().SetGroupID(uuid.New()).Exec(ctx)
	require.Error(t, err)
	assert.True(t, ent.IsConstraintError(err), "dangling group_id: want a constraint error, got %v", err)
	assert.False(t, isUniqueViolation(err), "a foreign-key violation must not be a unique violation: %v", err)
}

// TestReplaceAgentIdentityKeys_ConflictWithOtherAgent pins that a key already
// held by another agent in the project still maps to ErrIdentityKeyConflict
// now that only unique violations (not every constraint error) do.
func TestReplaceAgentIdentityKeys_ConflictWithOtherAgent(t *testing.T) {
	ctx := context.Background()
	s := NewAgentIdentityKeyStore(enttest.NewClient(t))
	projectID := uuid.NewString()

	require.NoError(t, s.ReplaceAgentIdentityKeys(ctx, uuid.NewString(), projectID, []string{"taken"}))
	err := s.ReplaceAgentIdentityKeys(ctx, uuid.NewString(), projectID, []string{"taken"})
	assert.ErrorIs(t, err, store.ErrIdentityKeyConflict)

	// The same key in a different project is not a conflict.
	require.NoError(t, s.ReplaceAgentIdentityKeys(ctx, uuid.NewString(), uuid.NewString(), []string{"taken"}))
}

// TestHubSettingSectionConstraints_MatchSchema pins hubSettingSectionConstraints
// against the generated ent schema so a rename of the section unique index or
// unique column fails on SQLite CI rather than only in Postgres integration tests.
func TestHubSettingSectionConstraints_MatchSchema(t *testing.T) {
	table := migrate.HubSettingsTable
	require.Equal(t, "hub_settings", table.Name)

	// The section column must be Unique, which produces Postgres's
	// hub_settings_section_key unique constraint.
	var foundSectionUniqueCol bool
	for _, col := range table.Columns {
		if col.Name == "section" {
			foundSectionUniqueCol = col.Unique
			break
		}
	}
	assert.True(t, foundSectionUniqueCol, "hub_settings.section column must be Unique (source of hub_settings_section_key)")
	assert.True(t, hubSettingSectionConstraints["hub_settings_section_key"])

	// The schema must declare the unique index hubsetting_section on section.
	var foundSectionUniqueIdx bool
	for _, idx := range table.Indexes {
		if idx.Name == "hubsetting_section" {
			require.True(t, idx.Unique, "index %q must be unique", idx.Name)
			require.Len(t, idx.Columns, 1, "index %q must cover a single column", idx.Name)
			assert.Equal(t, "section", idx.Columns[0].Name)
			foundSectionUniqueIdx = true
			break
		}
	}
	assert.True(t, foundSectionUniqueIdx, "hub_settings must define unique index hubsetting_section on section")
	assert.True(t, hubSettingSectionConstraints["hubsetting_section"])

	// Verify isHubSettingSectionConflict accepts both constraint names and
	// rejects unrelated constraints or non-unique errors.
	assert.True(t, isHubSettingSectionConflict(&pgconn.PgError{Code: pgUniqueViolation, ConstraintName: "hubsetting_section"}))
	assert.True(t, isHubSettingSectionConflict(&pgconn.PgError{Code: pgUniqueViolation, ConstraintName: "hub_settings_section_key"}))
	assert.False(t, isHubSettingSectionConflict(&pgconn.PgError{Code: pgUniqueViolation, ConstraintName: "hub_settings_pkey"}))
	assert.False(t, isHubSettingSectionConflict(&pgconn.PgError{Code: "23503", ConstraintName: "hubsetting_section"}))
}
