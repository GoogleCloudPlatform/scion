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

package entc

import (
	"testing"

	"ariga.io/atlas/sql/postgres"
	atlasschema "ariga.io/atlas/sql/schema"
	entschema "entgo.io/ent/dialect/sql/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizePostgresIndexPredicates(t *testing.T) {
	runDiff := func(t *testing.T, current, desired *atlasschema.Schema) []atlasschema.Change {
		t.Helper()
		hook := normalizePostgresIndexPredicates(entschema.DiffFunc(func(cur, des *atlasschema.Schema) ([]atlasschema.Change, error) {
			return postgres.DefaultDiff.SchemaDiff(cur, des)
		}))
		changes, err := hook.Diff(current, desired)
		require.NoError(t, err)
		return changes
	}

	makeSchema := func(table, index, pred string, unique bool, extraAttrs ...atlasschema.Attr) *atlasschema.Schema {
		col := atlasschema.NewStringColumn("c1", "character varying")
		idx := atlasschema.NewIndex(index).SetUnique(unique).AddParts(atlasschema.NewColumnPart(col))
		if pred != "" {
			idx.AddAttrs(&postgres.IndexPredicate{P: pred})
		}
		if len(extraAttrs) > 0 {
			idx.AddAttrs(extraAttrs...)
		}
		tbl := atlasschema.NewTable(table).AddColumns(col).AddIndexes(idx)
		return atlasschema.New("public").AddTables(tbl)
	}

	t.Run("exact_match_dropped_for_all_allowlisted_indexes", func(t *testing.T) {
		for key, pair := range postgresNormalizedIndexPredicates {
			t.Run(key.table+"/"+key.index, func(t *testing.T) {
				current := makeSchema(key.table, key.index, pair.current, false)
				desired := makeSchema(key.table, key.index, pair.desired, false)

				changes := runDiff(t, current, desired)
				assert.Empty(t, changes, "exact allowlist match must produce no schema changes")

				// Verify desired was not mutated.
				dt, ok := desired.Table(key.table)
				require.True(t, ok)
				di, ok := dt.Index(key.index)
				require.True(t, ok)
				gotDes, ok := indexPredicateValue(di.Attrs)
				require.True(t, ok)
				assert.Equal(t, pair.desired, gotDes)
			})
		}
	})

	const (
		convTable = "conversations"
		convIndex = "conversation_surface_external_ref"
		convDes   = "external_ref <> '' AND deleted_at IS NULL"
		convCur   = "(((external_ref)::text <> ''::text) AND (deleted_at IS NULL))"
	)

	t.Run("any_byte_difference_in_current_predicate_is_planned", func(t *testing.T) {
		variants := []struct {
			name string
			cur  string
		}{
			{"trailing_space", convCur + " "},
			{"leading_space", " " + convCur},
			{"lowercase_and", "(((external_ref)::text <> ''::text) and (deleted_at IS NULL))"},
			{"different_literal", "(((external_ref)::text <> 'other'::text) AND (deleted_at IS NULL))"},
			{"different_cast", "(((external_ref)::bpchar <> ''::text) AND (deleted_at IS NULL))"},
			{"missing_outer_paren", "((external_ref)::text <> ''::text) AND (deleted_at IS NULL)"},
			{"empty_predicate", ""},
		}
		for _, tc := range variants {
			t.Run(tc.name, func(t *testing.T) {
				current := makeSchema(convTable, convIndex, tc.cur, true)
				desired := makeSchema(convTable, convIndex, convDes, true)
				changes := runDiff(t, current, desired)
				assert.NotEmpty(t, changes, "current predicate differing by any byte must still plan")
			})
		}
	})

	t.Run("any_byte_difference_in_desired_predicate_is_planned", func(t *testing.T) {
		variants := []struct {
			name string
			des  string
		}{
			{"trailing_space", convDes + " "},
			{"lowercase_and", "external_ref <> '' and deleted_at IS NULL"},
			{"different_literal", "external_ref <> 'other' AND deleted_at IS NULL"},
			{"extra_parens", "(external_ref <> '' AND deleted_at IS NULL)"},
			{"empty_predicate", ""},
		}
		for _, tc := range variants {
			t.Run(tc.name, func(t *testing.T) {
				current := makeSchema(convTable, convIndex, convCur, true)
				desired := makeSchema(convTable, convIndex, tc.des, true)
				changes := runDiff(t, current, desired)
				assert.NotEmpty(t, changes, "desired predicate differing by any byte must still plan")
			})
		}
	})

	t.Run("unknown_index_is_planned", func(t *testing.T) {
		// Same predicate strings as an allowlisted entry, but on an unknown index name.
		current := makeSchema(convTable, "conversation_other_index", convCur, true)
		desired := makeSchema(convTable, "conversation_other_index", convDes, true)
		changes := runDiff(t, current, desired)
		assert.NotEmpty(t, changes, "unknown index name must not be suppressed")

		// Same index name and predicates, but on a different table.
		currentOtherTbl := makeSchema("other_table", convIndex, convCur, true)
		desiredOtherTbl := makeSchema("other_table", convIndex, convDes, true)
		changesOtherTbl := runDiff(t, currentOtherTbl, desiredOtherTbl)
		assert.NotEmpty(t, changesOtherTbl, "unknown table name must not be suppressed")
	})

	t.Run("non_predicate_change_on_allowlisted_index_is_planned", func(t *testing.T) {
		t.Run("unique_changed", func(t *testing.T) {
			current := makeSchema(convTable, convIndex, convCur, false)
			desired := makeSchema(convTable, convIndex, convDes, true)
			changes := runDiff(t, current, desired)
			assert.NotEmpty(t, changes, "Unique change on allowlisted index must still plan")
		})

		t.Run("index_type_changed", func(t *testing.T) {
			current := makeSchema(convTable, convIndex, convCur, true, &postgres.IndexType{T: "hash"})
			desired := makeSchema(convTable, convIndex, convDes, true, &postgres.IndexType{T: "btree"})
			changes := runDiff(t, current, desired)
			assert.NotEmpty(t, changes, "IndexType change on allowlisted index must still plan")
		})

		t.Run("index_columns_changed", func(t *testing.T) {
			// Both tables already have c1 and c2 (no AddColumn change), so the
			// only schema difference is the index's column parts (c1 vs c1, c2).
			c1Cur := atlasschema.NewStringColumn("c1", "character varying")
			c2Cur := atlasschema.NewStringColumn("c2", "character varying")
			curIdx := atlasschema.NewIndex(convIndex).SetUnique(true).
				AddParts(atlasschema.NewColumnPart(c1Cur)).
				AddAttrs(&postgres.IndexPredicate{P: convCur})
			current := atlasschema.New("public").AddTables(
				atlasschema.NewTable(convTable).AddColumns(c1Cur, c2Cur).AddIndexes(curIdx),
			)

			c1Des := atlasschema.NewStringColumn("c1", "character varying")
			c2Des := atlasschema.NewStringColumn("c2", "character varying")
			desIdx := atlasschema.NewIndex(convIndex).SetUnique(true).
				AddParts(atlasschema.NewColumnPart(c1Des), atlasschema.NewColumnPart(c2Des)).
				AddAttrs(&postgres.IndexPredicate{P: convDes})
			desired := atlasschema.New("public").AddTables(
				atlasschema.NewTable(convTable).AddColumns(c1Des, c2Des).AddIndexes(desIdx),
			)

			changes := runDiff(t, current, desired)
			require.Len(t, changes, 1)
			mt, ok := changes[0].(*atlasschema.ModifyTable)
			require.True(t, ok, "expected ModifyTable change, got %T", changes[0])
			require.Len(t, mt.Changes, 1)
			mi, ok := mt.Changes[0].(*atlasschema.ModifyIndex)
			require.True(t, ok, "expected ModifyIndex change, got %T", mt.Changes[0])
			assert.Equal(t, convIndex, mi.To.Name)
			assert.True(t, mi.Change.Is(atlasschema.ChangeParts), "expected ChangeParts on ModifyIndex")
		})
	})
}
