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
	"slices"

	"ariga.io/atlas/sql/postgres"
	atlasschema "ariga.io/atlas/sql/schema"
	entschema "entgo.io/ent/dialect/sql/schema"
)

type pgIndexKey struct {
	table string
	index string
}

type pgPredicatePair struct {
	// desired is the exact entsql.IndexWhere string declared in pkg/ent/schema.
	desired string
	// current is the exact predicate string Postgres reports via pg_get_expr.
	current string
}

// postgresNormalizedIndexPredicates maps each known partial index in
// pkg/ent/schema whose Postgres pg_get_expr output differs from Atlas's
// sqlx.MayWrap comparison (due to per-clause grouping parentheses and/or
// implicit ::text casts that SQLite does not accept) to its exact
// (desired, current) predicate pair.
//
// Keeping an exact-string allowlist instead of a general SQL comparator is
// intentionally conservative: a false mismatch only causes a redundant index
// re-plan (and is caught immediately by TestAutoMigrateNoOp_Postgres), whereas
// a false equivalence would silently skip a real migration.
//
// When adding a new partial index or changing an existing predicate in
// pkg/ent/schema, run TestAutoMigrateNoOp_Postgres against Postgres and add or
// update the corresponding entry here if Postgres reports a normalized form
// that Atlas treats as drift.
var postgresNormalizedIndexPredicates = map[pgIndexKey]pgPredicatePair{
	{table: "agents", index: "agent_deletion_state_retry"}: {
		desired: "deletion_state <> ''",
		current: "((deletion_state)::text <> ''::text)",
	},
	{table: "agents", index: "agent_harness_config_reconcile_pending"}: {
		desired: "harness_config IS NULL AND applied_config IS NOT NULL",
		current: "((harness_config IS NULL) AND (applied_config IS NOT NULL))",
	},
	{table: "agents", index: "agent_launch_deadline"}: {
		desired: "launch_state = 'active'",
		current: "((launch_state)::text = 'active'::text)",
	},
	{table: "agents", index: "agent_running_active"}: {
		desired: "deleted_at IS NULL AND phase = 'running'",
		current: "((deleted_at IS NULL) AND ((phase)::text = 'running'::text))",
	},
	{table: "conversations", index: "conversation_surface_external_ref"}: {
		desired: "external_ref <> '' AND deleted_at IS NULL",
		current: "(((external_ref)::text <> ''::text) AND (deleted_at IS NULL))",
	},
	{table: "delegation_adoptions", index: "delegationadoption_adopted_edge_id"}: {
		desired: "status = 'adopted'",
		current: "((status)::text = 'adopted'::text)",
	},
	{table: "external_identities", index: "externalidentity_user_id_federation"}: {
		desired: "provider = 'federation'",
		current: "((provider)::text = 'federation'::text)",
	},
	{table: "messages", index: "message_awaiting_session_created_id"}: {
		desired: "dispatch_state = 'awaiting_session'",
		current: "((dispatch_state)::text = 'awaiting_session'::text)",
	},
	{table: "messages", index: "message_awaiting_session_recipient_created_id"}: {
		desired: "dispatch_state = 'awaiting_session'",
		current: "((dispatch_state)::text = 'awaiting_session'::text)",
	},
	{table: "messages", index: "message_created_id"}: {
		desired: "dispatch_state = 'pending'",
		current: "((dispatch_state)::text = 'pending'::text)",
	},
	{table: "messages", index: "message_delivering_at"}: {
		desired: "dispatch_state = 'delivering'",
		current: "((dispatch_state)::text = 'delivering'::text)",
	},
	{table: "messages", index: "message_failed_created_id"}: {
		desired: "dispatch_state = 'failed'",
		current: "((dispatch_state)::text = 'failed'::text)",
	},
	{table: "messages", index: "message_non_mention_conv_channel_created_id"}: {
		desired: "type <> 'mention'",
		current: "((type)::text <> 'mention'::text)",
	},
	{table: "project_workspace_migration", index: "projectworkspacemigration_lease_expires_at"}: {
		desired: "state IN ('claimed', 'moving', 'committing', 'rolling_back')",
		current: "((state)::text = ANY ((ARRAY['claimed'::character varying, 'moving'::character varying, 'committing'::character varying, 'rolling_back'::character varying])::text[]))",
	},
	{table: "project_workspace_migration", index: "projectworkspacemigration_project_id"}: {
		desired: "state IN ('claimed', 'moving', 'committing', 'rolling_back', 'needs_attention')",
		current: "((state)::text = ANY ((ARRAY['claimed'::character varying, 'moving'::character varying, 'committing'::character varying, 'rolling_back'::character varying, 'needs_attention'::character varying])::text[]))",
	},
	{table: "trigger_events", index: "triggerevent_project_id_source_kind_body_sha256"}: {
		desired: "body_sha256 <> ''",
		current: "((body_sha256)::text <> ''::text)",
	},
	{table: "users", index: "user_home_issuer_federated_email"}: {
		desired: "kind = 'federated'",
		current: "((kind)::text = 'federated'::text)",
	},
	{table: "voice_proactive_updates", index: "voice_proactive_update_owner_topic_rev_unique"}: {
		desired: "topic <> ''",
		current: "((topic)::text <> ''::text)",
	},
	{table: "users", index: "user_scim_external_id"}: {
		desired: "kind = 'human'",
		current: "((kind)::text = 'human'::text)",
	},
}

// normalizePostgresIndexPredicates is an Ent schema DiffHook for Postgres that
// prevents spurious DROP+CREATE index plans for the allowlisted partial
// indexes in postgresNormalizedIndexPredicates.
//
// Before delegating to next.Diff, an inspected index in current has its
// IndexPredicate aligned to desired's predicate (on a cloned Attrs slice;
// desired is never mutated) ONLY when (table, index) is in the allowlist,
// desired's predicate equals entry.desired byte for byte, AND current's
// predicate equals entry.current byte for byte. All other index attributes
// (Unique, Parts, IndexType, Include, storage params, etc.), unknown indexes,
// and any byte difference in either predicate are left untouched so Atlas
// diffs and plans them normally.
func normalizePostgresIndexPredicates(next entschema.Differ) entschema.Differ {
	return entschema.DiffFunc(func(current, desired *atlasschema.Schema) ([]atlasschema.Change, error) {
		if current != nil && desired != nil {
			for _, desTable := range desired.Tables {
				curTable, ok := current.Table(desTable.Name)
				if !ok {
					continue
				}
				for _, desIdx := range desTable.Indexes {
					entry, ok := postgresNormalizedIndexPredicates[pgIndexKey{
						table: desTable.Name,
						index: desIdx.Name,
					}]
					if !ok {
						continue
					}
					desPred, ok := indexPredicateValue(desIdx.Attrs)
					if !ok || desPred != entry.desired {
						continue
					}
					curIdx, ok := curTable.Index(desIdx.Name)
					if !ok {
						continue
					}
					curPred, ok := indexPredicateValue(curIdx.Attrs)
					if !ok || curPred != entry.current {
						continue
					}
					curIdx.Attrs = replaceIndexPredicate(curIdx.Attrs, desPred)
				}
			}
		}
		return next.Diff(current, desired)
	})
}

func indexPredicateValue(attrs []atlasschema.Attr) (string, bool) {
	for _, a := range attrs {
		switch p := a.(type) {
		case *postgres.IndexPredicate:
			if p != nil {
				return p.P, true
			}
		case postgres.IndexPredicate:
			return p.P, true
		}
	}
	return "", false
}

func replaceIndexPredicate(attrs []atlasschema.Attr, pred string) []atlasschema.Attr {
	cloned := slices.Clone(attrs)
	for i, a := range cloned {
		switch a.(type) {
		case *postgres.IndexPredicate, postgres.IndexPredicate:
			cloned[i] = &postgres.IndexPredicate{P: pred}
		}
	}
	return cloned
}
