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

// TestPostgresPredicatesEquivalent_All13DriftingSchemaPredicates exercises
// every partial index in pkg/ent/schema that PostgreSQL 17.12 pg_get_expr
// normalized differently from Atlas's sqlx.MayWrap check.
func TestPostgresPredicatesEquivalent_All13DriftingSchemaPredicates(t *testing.T) {
	cases := []struct {
		index    string
		current  string
		desired  string
		textCols map[string]bool
	}{
		{
			index:    "agent_harness_config_reconcile_pending",
			current:  "((harness_config IS NULL) AND (applied_config IS NOT NULL))",
			desired:  "harness_config IS NULL AND applied_config IS NOT NULL",
			textCols: map[string]bool{"harness_config": true},
		},
		{
			index:    "agent_launch_deadline",
			current:  "((launch_state)::text = 'active'::text)",
			desired:  "launch_state = 'active'",
			textCols: map[string]bool{"launch_state": true},
		},
		{
			index:    "agent_running_active",
			current:  "((deleted_at IS NULL) AND ((phase)::text = 'running'::text))",
			desired:  "deleted_at IS NULL AND phase = 'running'",
			textCols: map[string]bool{"phase": true},
		},
		{
			index:    "conversation_surface_external_ref",
			current:  "(((external_ref)::text <> ''::text) AND (deleted_at IS NULL))",
			desired:  "external_ref <> '' AND deleted_at IS NULL",
			textCols: map[string]bool{"external_ref": true},
		},
		{
			index:    "delegationadoption_adopted_edge_id",
			current:  "((status)::text = 'adopted'::text)",
			desired:  "status = 'adopted'",
			textCols: map[string]bool{"status": true},
		},
		{
			index:    "externalidentity_user_id_federation",
			current:  "((provider)::text = 'federation'::text)",
			desired:  "provider = 'federation'",
			textCols: map[string]bool{"provider": true},
		},
		{
			index:    "message_awaiting_session_created_id",
			current:  "((dispatch_state)::text = 'awaiting_session'::text)",
			desired:  "dispatch_state = 'awaiting_session'",
			textCols: map[string]bool{"dispatch_state": true},
		},
		{
			index:    "message_awaiting_session_recipient_created_id",
			current:  "((dispatch_state)::text = 'awaiting_session'::text)",
			desired:  "dispatch_state = 'awaiting_session'",
			textCols: map[string]bool{"dispatch_state": true},
		},
		{
			index:    "message_created_id",
			current:  "((dispatch_state)::text = 'pending'::text)",
			desired:  "dispatch_state = 'pending'",
			textCols: map[string]bool{"dispatch_state": true},
		},
		{
			index:    "message_delivering_at",
			current:  "((dispatch_state)::text = 'delivering'::text)",
			desired:  "dispatch_state = 'delivering'",
			textCols: map[string]bool{"dispatch_state": true},
		},
		{
			index:    "message_failed_created_id",
			current:  "((dispatch_state)::text = 'failed'::text)",
			desired:  "dispatch_state = 'failed'",
			textCols: map[string]bool{"dispatch_state": true},
		},
		{
			index:    "triggerevent_project_id_source_kind_body_sha256",
			current:  "((body_sha256)::text <> ''::text)",
			desired:  "body_sha256 <> ''",
			textCols: map[string]bool{"body_sha256": true},
		},
		{
			index:    "user_home_issuer_federated_email",
			current:  "((kind)::text = 'federated'::text)",
			desired:  "kind = 'federated'",
			textCols: map[string]bool{"kind": true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.index, func(t *testing.T) {
			assert.True(t, postgresPredicatesEquivalent(tc.current, tc.desired, tc.textCols))
			assert.True(t, postgresPredicatesEquivalent(tc.desired, tc.current, tc.textCols))
		})
	}
}

func TestPostgresPredicatesEquivalent(t *testing.T) {
	textCols := map[string]bool{
		"external_ref": true,
		"phase":        true,
		"name":         true,
		"col":          true,
		"a":            true,
		"b":            true,
		"other_ref":    true,
	}

	equivalent := []struct {
		name    string
		current string
		desired string
	}{
		{
			name:    "conversation_deleted_at",
			current: "(deleted_at IS NOT NULL)",
			desired: "deleted_at IS NOT NULL",
		},
		{
			name:    "not_equal_bang_vs_angle",
			current: "((external_ref)::text <> ''::text)",
			desired: "external_ref != ''",
		},
		{
			name:    "boolean_and_keyword_case",
			current: "(active = true)",
			desired: "active = TRUE",
		},
		{
			name:    "quoted_identifier",
			current: `(("external_ref")::text <> ''::text)`,
			desired: "external_ref <> ''",
		},
		{
			name:    "same_precedence_or_and_grouped",
			current: "(((a = '1'::text) OR (b = '2'::text)) AND (c IS NULL))",
			desired: "(a = '1' OR b = '2') AND c IS NULL",
		},
		{
			name:    "escaped_quote_in_string_literal",
			current: "((name)::text <> 'it''s'::text)",
			desired: "name <> 'it''s'",
		},
		{
			name:    "not_comparison_parens",
			current: "((NOT (a = 1)))",
			desired: "NOT a = 1",
		},
		{
			name:    "not_and_parens",
			current: "(NOT ((a AND b)))",
			desired: "NOT (a AND b)",
		},
		{
			name:    "quoted_keyword_column_matches_itself",
			current: `("not" IS NULL)`,
			desired: `"not" IS NULL`,
		},
	}

	for _, tc := range equivalent {
		t.Run("equivalent/"+tc.name, func(t *testing.T) {
			assert.True(t, postgresPredicatesEquivalent(tc.current, tc.desired, textCols))
			assert.True(t, postgresPredicatesEquivalent(tc.desired, tc.current, textCols))
		})
	}

	different := []struct {
		name    string
		current string
		desired string
	}{
		{
			name:    "different_string_literal",
			current: "(((external_ref)::text <> 'other'::text) AND (deleted_at IS NULL))",
			desired: "external_ref <> '' AND deleted_at IS NULL",
		},
		{
			name:    "string_literal_case_sensitive",
			current: "((phase)::text = 'Running'::text)",
			desired: "phase = 'running'",
		},
		{
			name:    "is_null_vs_is_not_null",
			current: "(deleted_at IS NULL)",
			desired: "deleted_at IS NOT NULL",
		},
		{
			name:    "and_vs_or",
			current: "(((external_ref)::text <> ''::text) OR (deleted_at IS NULL))",
			desired: "external_ref <> '' AND deleted_at IS NULL",
		},
		{
			name:    "operator_precedence_differs",
			current: "(((a = 1) OR (b = 2)) AND (c = 3))",
			desired: "a = 1 OR (b = 2 AND c = 3)",
		},
		{
			name:    "different_operator",
			current: "((external_ref)::text = ''::text)",
			desired: "external_ref <> ''",
		},
		{
			name:    "different_column",
			current: "((other_ref)::text <> ''::text)",
			desired: "external_ref <> ''",
		},
		{
			name:    "cast_inside_string_literal_preserved",
			current: "((col)::text = 'foo::text'::text)",
			desired: "col = 'foo'",
		},
		{
			name:    "parens_inside_string_literal_preserved",
			current: "((col)::text = '(a)'::text)",
			desired: "col = 'a'",
		},
		{
			name:    "non_string_cast_fails_closed",
			current: "((col)::integer = 1)",
			desired: "col = 1",
		},
		{
			name:    "unsupported_syntax_fails_closed",
			current: "((status)::text = ANY (ARRAY['a'::text, 'b'::text]))",
			desired: "status IN ('a', 'b')",
		},
		// review-1 Required #1: grouping/precedence differences across NOT, IS, comparisons, AND/OR.
		{
			name:    "not_is_null_grouping_opposite",
			current: "(NOT a) IS NULL",
			desired: "NOT (a IS NULL)",
		},
		{
			name:    "and_eq_false_grouping",
			current: "(a AND b) = false",
			desired: "a AND (b = false)",
		},
		{
			name:    "and_is_false_grouping",
			current: "(a AND b) IS FALSE",
			desired: "a AND (b IS FALSE)",
		},
		{
			name:    "or_eq_false_grouping",
			current: "(a OR b) = false",
			desired: "a OR (b = false)",
		},
		{
			name:    "nested_comparison_grouping",
			current: "(a = 1) = (b = 2)",
			desired: "a = (1 = (b = 2))",
		},
		{
			name:    "not_eq_grouping",
			current: "(NOT a) = 1",
			desired: "NOT (a = 1)",
		},
		// review-1 Optional #1: quoted identifiers must not be conflated with keywords or expressions.
		{
			name:    "quoted_true_identifier_vs_bool_literal",
			current: `"true" = true`,
			desired: "true = true",
		},
		{
			name:    "quoted_expression_text_vs_comparison",
			current: `"a = 'x'"`,
			desired: "a = 'x'",
		},
		{
			name:    "quoted_uppercase_ident_vs_unquoted",
			current: `"External_Ref" <> ''`,
			desired: "external_ref <> ''",
		},
		// review-1 verify Required #1: conservative ::text stripping only on string literals & varchar/text columns.
		{
			name:    "number_text_cast_vs_uncast",
			current: "1::text = '01'",
			desired: "1 = '01'",
		},
		{
			name:    "number_text_cast_gt_vs_uncast",
			current: "10::text > '2'",
			desired: "10 > '2'",
		},
		{
			name:    "bool_text_cast_vs_uncast",
			current: "true::text = 't'",
			desired: "true = 't'",
		},
		{
			name:    "compound_expr_text_cast_vs_uncast",
			current: "(a = 1)::text = 't'",
			desired: "(a = 1) = 't'",
		},
		{
			name:    "null_text_cast_vs_uncast",
			current: "NULL::text IS NULL",
			desired: "NULL IS NULL",
		},
		{
			name:    "bpchar_cast_vs_text_cast",
			current: "col::bpchar = 'a '",
			desired: "col::text = 'a '",
		},
		{
			name:    "bpchar_cast_vs_uncast",
			current: "col::bpchar = 'a '",
			desired: "col = 'a '",
		},
		{
			name:    "varchar_cast_fails_closed",
			current: "col::varchar = 'a'",
			desired: "col = 'a'",
		},
		{
			name:    "non_text_column_text_cast_fails_closed",
			current: "((retries)::text = '01'::text)",
			desired: "retries = '01'",
		},
		// review-1 verify Optional #1: unquoted reserved keywords rejected in atom position.
		{
			name:    "unquoted_and_vs_quoted_and",
			current: "and = 1",
			desired: `"and" = 1`,
		},
		{
			name:    "unquoted_is_vs_quoted_is",
			current: "is = 1",
			desired: `"is" = 1`,
		},
	}

	for _, tc := range different {
		t.Run("different/"+tc.name, func(t *testing.T) {
			assert.False(t, postgresPredicatesEquivalent(tc.current, tc.desired, textCols))
			assert.False(t, postgresPredicatesEquivalent(tc.desired, tc.current, textCols))
		})
	}
}

func TestNormalizePostgresIndexPredicates_DiffHook(t *testing.T) {
	makeSchema := func(pred string, extraAttr ...atlasschema.Attr) *atlasschema.Schema {
		col := atlasschema.NewStringColumn("external_ref", "character varying")
		idx := atlasschema.NewIndex("conversation_surface_external_ref").
			AddParts(atlasschema.NewColumnPart(col))
		if pred != "" {
			idx.AddAttrs(&postgres.IndexPredicate{P: pred})
		}
		if len(extraAttr) > 0 {
			idx.AddAttrs(extraAttr...)
		}
		tbl := atlasschema.NewTable("conversations").
			AddColumns(col).
			AddIndexes(idx)
		return atlasschema.New("public").AddTables(tbl)
	}

	t.Run("aligns_equivalent_predicate_without_mutating_desired", func(t *testing.T) {
		current := makeSchema("(((external_ref)::text <> ''::text) AND (deleted_at IS NULL))")
		desired := makeSchema("external_ref <> '' AND deleted_at IS NULL")

		var seenCurPred, seenDesPred string
		hook := normalizePostgresIndexPredicates(entschema.DiffFunc(func(cur, des *atlasschema.Schema) ([]atlasschema.Change, error) {
			ct, ok := cur.Table("conversations")
			require.True(t, ok)
			ci, ok := ct.Index("conversation_surface_external_ref")
			require.True(t, ok)
			seenCurPred, _ = indexPredicateValue(ci.Attrs)

			dt, ok := des.Table("conversations")
			require.True(t, ok)
			di, ok := dt.Index("conversation_surface_external_ref")
			require.True(t, ok)
			seenDesPred, _ = indexPredicateValue(di.Attrs)
			return nil, nil
		}))

		_, err := hook.Diff(current, desired)
		require.NoError(t, err)
		assert.Equal(t, "external_ref <> '' AND deleted_at IS NULL", seenCurPred)
		assert.Equal(t, "external_ref <> '' AND deleted_at IS NULL", seenDesPred)
	})

	t.Run("preserves_genuine_predicate_difference", func(t *testing.T) {
		current := makeSchema("(((external_ref)::text <> 'other'::text) AND (deleted_at IS NULL))")
		desired := makeSchema("external_ref <> '' AND deleted_at IS NULL")

		var seenCurPred string
		hook := normalizePostgresIndexPredicates(entschema.DiffFunc(func(cur, _ *atlasschema.Schema) ([]atlasschema.Change, error) {
			ct, ok := cur.Table("conversations")
			require.True(t, ok)
			ci, ok := ct.Index("conversation_surface_external_ref")
			require.True(t, ok)
			seenCurPred, _ = indexPredicateValue(ci.Attrs)
			return nil, nil
		}))

		_, err := hook.Diff(current, desired)
		require.NoError(t, err)
		assert.Equal(t, "(((external_ref)::text <> 'other'::text) AND (deleted_at IS NULL))", seenCurPred)
	})

	t.Run("preserves_other_index_attrs_when_aligning_predicate", func(t *testing.T) {
		current := makeSchema("((external_ref)::text <> ''::text)", &postgres.IndexType{T: "hash"})
		desired := makeSchema("external_ref <> ''", &postgres.IndexType{T: "btree"})

		var seenType string
		hook := normalizePostgresIndexPredicates(entschema.DiffFunc(func(cur, _ *atlasschema.Schema) ([]atlasschema.Change, error) {
			ct, ok := cur.Table("conversations")
			require.True(t, ok)
			ci, ok := ct.Index("conversation_surface_external_ref")
			require.True(t, ok)
			for _, a := range ci.Attrs {
				if it, ok := a.(*postgres.IndexType); ok {
					seenType = it.T
				}
			}
			return nil, nil
		}))

		_, err := hook.Diff(current, desired)
		require.NoError(t, err)
		assert.Equal(t, "hash", seenType, "non-predicate index attributes must remain untouched so Atlas still diffs them")
	})

	t.Run("does_not_align_text_cast_on_integer_column", func(t *testing.T) {
		makeIntSchema := func(pred string) *atlasschema.Schema {
			col := atlasschema.NewIntColumn("retries", "integer")
			idx := atlasschema.NewIndex("jobs_retries").
				AddParts(atlasschema.NewColumnPart(col)).
				AddAttrs(&postgres.IndexPredicate{P: pred})
			tbl := atlasschema.NewTable("jobs").AddColumns(col).AddIndexes(idx)
			return atlasschema.New("public").AddTables(tbl)
		}

		current := makeIntSchema("((retries)::text = '01'::text)")
		desired := makeIntSchema("retries = '01'")

		var seenCurPred string
		hook := normalizePostgresIndexPredicates(entschema.DiffFunc(func(cur, _ *atlasschema.Schema) ([]atlasschema.Change, error) {
			ct, ok := cur.Table("jobs")
			require.True(t, ok)
			ci, ok := ct.Index("jobs_retries")
			require.True(t, ok)
			seenCurPred, _ = indexPredicateValue(ci.Attrs)
			return nil, nil
		}))

		_, err := hook.Diff(current, desired)
		require.NoError(t, err)
		assert.Equal(t, "((retries)::text = '01'::text)", seenCurPred, "text cast on integer column must not be stripped")
	})

	t.Run("does_not_align_text_cast_on_bpchar_column", func(t *testing.T) {
		makeCharSchema := func(pred string) *atlasschema.Schema {
			col := atlasschema.NewStringColumn("code", "bpchar")
			idx := atlasschema.NewIndex("items_code").
				AddParts(atlasschema.NewColumnPart(col)).
				AddAttrs(&postgres.IndexPredicate{P: pred})
			tbl := atlasschema.NewTable("items").AddColumns(col).AddIndexes(idx)
			return atlasschema.New("public").AddTables(tbl)
		}

		current := makeCharSchema("((code)::text = 'a '::text)")
		desired := makeCharSchema("code = 'a '")

		var seenCurPred string
		hook := normalizePostgresIndexPredicates(entschema.DiffFunc(func(cur, _ *atlasschema.Schema) ([]atlasschema.Change, error) {
			ct, ok := cur.Table("items")
			require.True(t, ok)
			ci, ok := ct.Index("items_code")
			require.True(t, ok)
			seenCurPred, _ = indexPredicateValue(ci.Attrs)
			return nil, nil
		}))

		_, err := hook.Diff(current, desired)
		require.NoError(t, err)
		assert.Equal(t, "((code)::text = 'a '::text)", seenCurPred, "text cast on bpchar column must not be stripped")
	})
}
