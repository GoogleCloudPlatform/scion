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

package main

import (
	"strings"
	"time"
)

// The fixture is a Go-defined spec that seeds at least one representative row
// per table of the hub schema, deliberately exercising the edge cases that most
// often break a SQLite->Postgres migration:
//
//   - NULL optional fields    (nullable columns left unset)
//   - max-length strings      (multi-kilobyte text values)
//   - nested / unicode JSON   (emoji + multi-byte scripts in JSON columns)
//   - soft-deleted rows       (deleted_at populated alongside a live row)
//
// IDs are shared across tables (a single project/user/agent/broker/...) so the
// fixture is internally coherent — foreign keys point at rows that exist —
// even though the loader disables FK enforcement while inserting in spec order.

// Shared, stable identifiers referenced across multiple tables.
const (
	projectID      = "11111111-1111-1111-1111-111111111111"
	userID         = "22222222-2222-2222-2222-222222222222"
	agentID        = "33333333-3333-3333-3333-333333333333"
	brokerID       = "44444444-4444-4444-4444-444444444444"
	groupID        = "55555555-5555-5555-5555-555555555555"
	policyID       = "66666666-6666-6666-6666-666666666666"
	subID          = "77777777-7777-7777-7777-777777777777"
	messageID      = "88888888-8888-8888-8888-888888888888"
	conversationID = "99999999-9999-9999-9999-999999999999"
	roleDefID      = "aa000000-0000-0000-0000-000000000001"
	limitDefID     = "bb000000-0000-0000-0000-000000000001"
	constraintID   = "ac100000-0000-0000-0000-000000000001"
	// groupConversationID is a group conversation (chat thread) filed into
	// threadGroupID.
	groupConversationID = "99999999-9999-9999-9999-999999999998"
	threadGroupID       = "7a000000-0000-0000-0000-000000000001"
	// federatedUserID is a federated account (users.kind = federated) of
	// visitorIssuer, bound to projectID by visitorRuleID and excluded from
	// minimalVisitorRuleID.
	federatedUserID      = "22222222-2222-2222-2222-2222222222fe"
	visitorRoleDefID     = "aa000000-0000-0000-0000-000000000002"
	visitorRuleID        = "f1500000-0000-0000-0000-000000000001"
	minimalVisitorRuleID = "f1500000-0000-0000-0000-000000000002"
	// visitorIssuer is a normalized issuer URL (no trailing slash) and
	// visitorDomain a normalized visitor rule domain (lower case, exact).
	visitorIssuer = "https://issuer.fixture.example"
	visitorDomain = "partner.example"

	webhookEndpointID          = "e0100000-0000-0000-0000-000000000001"
	triggerID                  = "e0200000-0000-0000-0000-000000000001"
	triggerEventID             = "e0300000-0000-0000-0000-000000000001"
	triggerFireID              = "e0400000-0000-0000-0000-000000000001"
	triggerSubjectClaimID      = "e0500000-0000-0000-0000-000000000001"
	chatTriggerProjectSourceID = "e0600000-0000-0000-0000-000000000001"
)

// baseTime is a fixed timestamp so the generated fixture is byte-reproducible
// across runs (no time.Now()).
var baseTime = time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)

// maxLenString is a deliberately long value used to exercise large TEXT
// handling and column-length assumptions.
var maxLenString = strings.Repeat("x", 8192)

// unicodeJSON is a nested JSON document mixing emoji and multi-byte scripts.
const unicodeJSON = `{"team":"🚀 platform-éñ","nested":{"langs":["日本語","العربية","emoji 😀"],"depth":{"level":2,"ok":true}}}`

// nestedConfigJSON is a representative nested config blob.
const nestedConfigJSON = `{"harness":"claude","env":{"LOG_LEVEL":"debug","UNICODE":"naïve café 北京"},"args":["--flag","value"]}`

// TableFixture is the seed data for a single table.
type TableFixture struct {
	Table string
	Rows  []row
}

// row is a column->value map. Nil values become SQL NULL; bool becomes 0/1;
// time.Time and []byte are passed through to the driver.
type row map[string]any

// Spec returns the ordered fixture set for every hub table. Parent rows
// (projects, users, ...) are listed before the rows that reference them.
func Spec() []TableFixture {
	return []TableFixture{
		// ---- Core identities referenced elsewhere ----
		{Table: "projects", Rows: []row{
			{ // full row with nested/unicode JSON labels
				"id": projectID, "name": "Platform", "slug": "platform",
				"git_remote": "https://github.com/example/platform.git",
				"labels":     unicodeJSON, "annotations": `{"note":"primary"}`,
				"created_at": baseTime, "updated_at": baseTime,
				"owner_id": userID,
			},
			{ // minimal row: nullable optionals (git_remote, labels, owner...) left NULL
				"id": "11111111-1111-1111-1111-1111111111aa", "name": "Minimal Project",
				"slug": "minimal-project",
			},
		}},
		{Table: "users", Rows: []row{
			{
				"id": userID, "email": "alice@example.com", "display_name": "Alice",
				"role": "admin", "status": "active",
				"preferences": `{"theme":"dark"}`, "created_at": baseTime,
			},
			{ // max-length display_name edge case + NULL avatar_url
				"id":    "22222222-2222-2222-2222-2222222222aa",
				"email": "long@example.com", "display_name": maxLenString,
			},
			{ // federated account: synthetic .invalid email, real address in
				// federated_email, scoped by home_issuer
				"id":           federatedUserID,
				"email":        "fed+" + federatedUserID + "@issuer.fixture.example.invalid",
				"display_name": "Visitor", "role": "member", "status": "active",
				"kind": "federated", "home_issuer": visitorIssuer,
				"federated_email": "visitor@" + visitorDomain, "created_at": baseTime,
			},
			{ // user of the stopping forced deletion below: status deleting
				"id": "22222222-2222-2222-2222-2222222222d1", "email": "deleting@example.com",
				"display_name": "Deleting", "role": "member", "status": "deleting",
				"created_at": baseTime,
			},
		}},
		{Table: "runtime_brokers", Rows: []row{
			{
				"id": brokerID, "name": "broker-1", "slug": "broker-1",
				"status": "online", "created_at": baseTime, "updated_at": baseTime,
				"capabilities": `{"webPty":true,"sync":true,"attach":false}`,
			},
		}},
		{Table: "agents", Rows: []row{
			{ // live agent with nested/unicode JSON
				"id": agentID, "agent_id": agentID, "name": "worker", "template": "claude",
				"project_id": projectID, "labels": unicodeJSON,
				"applied_config": nestedConfigJSON,
				"created_at":     baseTime, "updated_at": baseTime,
				"phase": "running", "state_version": 1,
				// WP1 slice 3: the bound launch run and the broker's
				// effective-configuration echo.
				"launch_id": "44444444-4444-4444-4444-4444444444aa", "launch_run_id": "55555555-5555-5555-5555-5555555555aa",
				"run_id": "55555555-5555-5555-5555-5555555555aa",
				"effective_config": `{"runId":"55555555-5555-5555-5555-5555555555aa","template":"claude",` +
					`"templateHash":"sha256:ab","harness":"claude","model":"claude-opus","brokerId":"` + brokerID + `",` +
					`"brokerBuild":"v1.2.3","source":"sync","reportedAt":"2026-01-01T00:00:00Z"}`,
			},
			{ // soft-deleted agent (deleted_at populated)
				"id": "33333333-3333-3333-3333-3333333333aa", "agent_id": "33333333-3333-3333-3333-3333333333aa",
				"name": "deleted-worker", "template": "claude", "project_id": projectID,
				"created_at": baseTime, "updated_at": baseTime, "deleted_at": baseTime,
				"phase": "stopped", "state_version": 2,
			},
		}},

		// ---- Permissions ----
		{Table: "groups", Rows: []row{
			{
				"id": groupID, "name": "Engineering", "slug": "engineering",
				"description": "Eng team", "labels": unicodeJSON,
				"created_at": baseTime, "updated_at": baseTime,
				"group_type": "explicit",
			},
			{
				"id": "98000000-0000-0000-0000-000000000001", "name": "Platform Child", "slug": "platform-child",
				"group_type": "explicit",
			},
		}},
		{Table: "group_child_groups", Rows: []row{
			{
				"group_id": groupID, "parent_group_id": "98000000-0000-0000-0000-000000000001",
			},
		}},
		{Table: "group_memberships", Rows: []row{
			{
				"id":       "6f000000-0000-0000-0000-000000000001",
				"group_id": groupID, "user_id": userID, "role": "owner", "added_at": baseTime,
			},
			{
				"id":       "6f000000-0000-0000-0000-000000000002",
				"group_id": groupID, "agent_id": agentID, "role": "member", "added_at": baseTime,
			},
		}},
		{Table: "access_constraints", Rows: []row{
			{
				"id": constraintID, "name": "fixture-max-perms",
				"subject_kind": "principal", "subject_principal_type": "user",
				"subject_principal_id": userID,
				"scope_type":           "system", "scope_id": "",
				"maximum_permissions": `["agent.read","agent.list"]`,
				"disabled":            false,
				"created":             baseTime, "updated": baseTime,
			},
		}},
		{Table: "access_constraint_history", Rows: []row{
			{
				"event_id": "ae100000-0000-4000-8000-000000000001", "constraint_id": constraintID,
				"occurred_at": baseTime, "operation": "create",
				"actor_kind": "user", "actor_id": userID,
				"correlation_id": "fixture-access-constraint-create",
				"after_revision": int64(1), "classification": "tighten",
				"impact_counts_json":  `{"agents":1,"users":1,"projects":0}`,
				"changed_fields_json": `["maximum_permissions"]`,
			},
		}},
		{Table: "access_policies", Rows: []row{
			{
				"id": policyID, "name": "Allow Read", "description": "read agents",
				"scope_type": "hub", "resource_type": "agent",
				"actions": `["read","list"]`, "effect": "allow", "priority": 10,
				"conditions": unicodeJSON,
				"created_at": baseTime, "updated_at": baseTime,
			},
		}},
		{Table: "policy_bindings", Rows: []row{
			{
				"id":        "b1000000-0000-0000-0000-000000000001",
				"policy_id": policyID, "principal_type": "user", "user_id": userID,
			},
			{
				"id":        "b1000000-0000-0000-0000-000000000002",
				"policy_id": policyID, "principal_type": "group", "group_id": groupID,
			},
		}},

		// ---- Config / scoped values ----
		{Table: "env_vars", Rows: []row{
			{
				"id": "e0000000-0000-0000-0000-000000000001", "key": "LOG_LEVEL", "value": "debug",
				"scope": "project", "scope_id": projectID, "created_at": baseTime, "updated_at": baseTime,
			},
		}},
		{Table: "secrets", Rows: []row{
			{ // long encrypted_value exercises large TEXT
				"id": "5ec00000-0000-0000-0000-000000000001", "key": "API_KEY",
				"encrypted_value": maxLenString, "scope": "project", "scope_id": projectID,
				"secret_type": "environment", "created_at": baseTime, "updated_at": baseTime,
			},
		}},
		{Table: "pending_secrets", Rows: []row{
			{ // an agent-written user secret awaiting the owner's approval
				"id": "5ec10000-0000-0000-0000-000000000001", "key": "TOOL_AUTH",
				"secret_type": "file", "target": "~/.config/tool/creds.json",
				"scope": "user", "scope_id": userID, "allow_progeny": true,
				"injection_mode": "as_needed", "value_ref": "enc:v1:test-value-1", "value_len": 12,
				"agent_id": agentID, "agent_slug": "fixture-agent", "project_id": projectID,
				"project_name": "fixture-project", "created": baseTime, "updated": baseTime,
				"replaces_secret_id": "5ec00000-0000-0000-0000-000000000001", "replaces_version": 1,
				"expires_at": baseTime.Add(7 * 24 * time.Hour),
			},
		}},
		{Table: "pending_secret_held_refs", Rows: []row{
			{ // an externally held pending secret reference tracked for orphan sweep
				"id":         "5ec20000-0000-0000-0000-000000000001",
				"pending_id": "5ec10000-0000-0000-0000-000000000001",
				"value_ref":  "gcpsm:projects/fixture-project/secrets/scion-fixture00000-pending-5ec10000-0000-0000-0000-000000000001",
				"created_at": baseTime,
			},
		}},
		{Table: "templates", Rows: []row{
			{
				"id": "7e000000-0000-0000-0000-000000000001", "name": "claude", "slug": "claude",
				"harness": "claude", "scope": "global", "status": "active",
				"created_at": baseTime, "updated_at": baseTime,
			},
		}},
		{Table: "harness_configs", Rows: []row{
			{
				"id": "4a000000-0000-0000-0000-000000000001", "name": "claude-web", "slug": "claude-web",
				"harness": "claude", "config": nestedConfigJSON, "scope": "global",
				"status": "active", "created_at": baseTime, "updated_at": baseTime,
			},
		}},

		// ---- Brokers / project wiring ----
		{Table: "project_contributors", Rows: []row{
			{
				"project_id": projectID, "broker_id": brokerID, "broker_name": "broker-1",
				"mode": "connected", "status": "online", "last_seen": baseTime,
			},
		}},
		{Table: "project_sync_state", Rows: []row{
			{
				"project_id": projectID, "broker_id": brokerID, "last_sync_time": baseTime,
				"last_commit_sha": "deadbeefcafe", "file_count": 42, "total_bytes": 123456,
			},
		}},
		{Table: "broker_dispatch", Rows: []row{
			{
				"id": "bd000000-0000-0000-0000-000000000001", "broker_id": brokerID,
				"agent_id": agentID, "agent_slug": agentID, "project_id": projectID,
				"op": "message", "args": `{"message":"hello"}`, "state": "pending",
				"created_at": baseTime, "updated_at": baseTime,
			},
		}},
		{Table: "broker_secrets", Rows: []row{
			{ // BLOB column
				"broker_id": brokerID, "secret_key": []byte{0x01, 0x02, 0x03, 0x04, 0xfe, 0xff},
				"algorithm": "hmac-sha256", "created_at": baseTime, "status": "active",
			},
		}},
		{Table: "broker_reported_runs", Rows: []row{
			{ // an entry of the fixture agent reported off its assigned broker
				"id": "b7000000-0000-0000-0000-000000000001", "agent_id": agentID,
				"run_id": "fixture-run-1", "broker_id": brokerID, "seen_at": baseTime,
			},
		}},
		{Table: "runtime_orphans", Rows: []row{
			{ // an instance a broker reported with no hub agent
				"id": "b8000000-0000-0000-0000-000000000001", "kind": "instance", "broker_id": brokerID,
				"runtime_target": "docker", "project_id": projectID, "slug": "fixture-orphan",
				"agent_id": "", "run_id": "fixture-run-2", "reason": "no_agent", "observed_phase": "running",
				"first_seen_at": baseTime, "last_seen_at": baseTime, "missed_inventories": 0,
				"action_state": "none", "action_error": "",
			},
		}},
		{Table: "broker_join_tokens", Rows: []row{
			{
				"broker_id": brokerID, "token_hash": "abc123hash", "expires_at": baseTime.Add(time.Hour),
				"created_at": baseTime, "created_by": userID,
			},
		}},

		// ---- Notifications / messaging ----
		{Table: "notification_subscriptions", Rows: []row{
			{
				"id": subID, "scope": "agent", "agent_id": agentID, "subscriber_type": "user",
				"subscriber_id": userID, "project_id": projectID,
				"trigger_activities": `["COMPLETED","WAITING_FOR_INPUT"]`,
				"created_at":         baseTime, "created_by": userID,
			},
		}},
		{Table: "notifications", Rows: []row{
			{
				"id": "0t000000-0000-0000-0000-000000000001", "subscription_id": subID,
				"agent_id": agentID, "project_id": projectID, "subscriber_type": "user",
				"subscriber_id": userID, "status": "COMPLETED", "message": "agent completed 🎉",
				"created_at": baseTime,
			},
		}},
		{Table: "subscription_templates", Rows: []row{
			{
				"id": "57000000-0000-0000-0000-000000000001", "name": "All Events",
				"scope": "project", "trigger_activities": `["COMPLETED","ERROR"]`,
				"project_id": projectID, "created_by": userID,
			},
		}},
		{Table: "messages", Rows: []row{
			{ // NULL hold_until and not_reached_at exercise the nullable hold/proof columns
				"id": messageID, "project_id": projectID,
				"sender": "user:alice", "sender_id": userID, "recipient": "agent:worker",
				"recipient_id": agentID, "msg": "do the thing — café ☕", "type": "instruction",
				"agent_id": agentID, "created_at": baseTime,
			},
			{ // held message in awaiting_session (ptone/scion#7881): populated hold_until and hold_launch_id
				"id": "88888888-8888-8888-8888-888888888889", "project_id": projectID,
				"sender": "user:alice", "sender_id": userID, "recipient": "agent:worker",
				"recipient_id": agentID, "msg": "held until session connects", "type": "instruction",
				"agent_id": agentID, "dispatch_state": "awaiting_session",
				"hold_until": baseTime.Add(10 * time.Minute), "hold_launch_id": "55555555-5555-5555-5555-5555555555aa",
				"created_at": baseTime,
			},
		}},
		{Table: "agent_delivery_holds", Rows: []row{
			{ // per-agent hold marker paired with the awaiting_session message row above (ptone/scion#7881)
				"agent_id": agentID, "hold_until": baseTime.Add(10 * time.Minute),
				"launch_id": "55555555-5555-5555-5555-5555555555aa", "held_count": 1,
				"created": baseTime,
			},
		}},
		{Table: "agent_readiness_streaks", Rows: []row{
			{ // per-agent consecutive not_ready readiness streak (ptone/scion#11422)
				"agent_id": agentID, "run_id": "55555555-5555-5555-5555-5555555555aa",
				"consecutive": 3, "first_failure_at": baseTime,
				"last_failure_at": baseTime.Add(2 * time.Minute),
				"last_reason":     "pane_unmatched", "last_detail": "prompt >",
			},
		}},
		{Table: "agent_suspend_screens", Rows: []row{
			{ // saved terminal screen before suspend (ptone/scion#8530)
				"id": "5c000000-0000-0000-0000-000000000001", "agent_id": agentID,
				"content": "\x1b[32mready>\x1b[0m last pane\n", "truncated": false,
				"captured_at": baseTime,
			},
		}},
		{Table: "project_git_ssh_keys", Rows: []row{
			{ // dedicated project Git SSH key metadata (ptone/scion#1421)
				"id": "5d000000-0000-0000-0000-000000000001", "project_id": projectID,
				"public_key":  "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFixturePlaceholderPublicKeyOnly",
				"fingerprint": "SHA256:fixtureplaceholderfingerprint", "key_type": "ssh-ed25519",
				"version": 1, "key_version": 1, "created_by": userID, "created_at": baseTime,
				"known_hosts": "", "known_hosts_source": "",
			},
		}},
		{Table: "app_snapshots", Rows: []row{
			{ // immutable Scion Application snapshot catalog entry (ptone/scion#11027)
				"digest": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				"name":   "fixture-app", "version": "1.0.0", "mount_name": "fixture-app",
				"total_bytes": 2048, "file_count": 3, "has_binaries": true,
				"source_url": "https://github.com/example/fixture-app", "source_commit": "0123456789abcdef0123456789abcdef01234567",
				"created_at": baseTime,
			},
		}},
		{Table: "project_app_bindings", Rows: []row{
			{ // project binding to the snapshot above (ptone/scion#11027)
				"id": "5e000000-0000-0000-0000-000000000001", "project_id": projectID,
				"source_kind": "scm", "source_url": "https://github.com/example/fixture-app",
				"ref": "v1.0.0", "commit": "0123456789abcdef0123456789abcdef01234567",
				"digest": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				"name":   "fixture-app", "version": "1.0.0", "mount_name": "fixture-app",
				"path_on_path": true, "defaults_digest": "", "apply_state": "ok",
				"history": "[]", "revision": 1, "created_at": baseTime, "updated_at": baseTime,
				"updated_by": userID,
			},
		}},
		// ---- Choice prompt decisions ----
		{Table: "decisions", Rows: []row{
			{ // decided version of a hub-numbered key, in a conversation, with a default and an intro
				"id": "dc000000-0000-0000-0000-000000000002", "project_id": projectID,
				"conversation_id": conversationID, "message_id": messageID, "position": 0,
				"asker_agent_id": agentID, "asker_agent_name": "worker",
				"key": "1", "key_norm": "1", "key_source": "hub", "version": 2,
				"question":          "Ship the feature now? — café ☕",
				"choices":           `[{"id":"1","label":"yes"},{"id":"2","label":"no — später"}]`,
				"default_choice_id": "1", "intro_length": 12, "status": "decided",
				"created_at": baseTime, "decided_at": baseTime.Add(time.Minute),
			},
			{ // replaced version 1 of the same key: nullable conversation and default left NULL
				"id": "dc000000-0000-0000-0000-000000000001", "project_id": projectID,
				"message_id": messageID, "position": 1,
				"asker_agent_id": agentID, "asker_agent_name": "worker",
				"key": "1", "key_norm": "1", "key_source": "hub", "version": 1,
				"question": "Ship the feature?", "choices": `[{"id":"1","label":"yes"},{"id":"2","label":"no"}]`,
				"status": "replaced", "replaced_by_id": "dc000000-0000-0000-0000-000000000002",
				"created_at": baseTime, "replaced_at": baseTime,
			},
			{ // withdrawn decision version with reason (ptone/scion#8190)
				"id": "dc000000-0000-0000-0000-000000000003", "project_id": projectID,
				"conversation_id": conversationID, "message_id": messageID, "position": 2,
				"asker_agent_id": agentID, "asker_agent_name": "worker",
				"key": "D-WD", "key_norm": "d-wd", "key_source": "agent", "version": 1,
				"question": "Obsolete rollout check?", "choices": `[{"id":"1","label":"yes"},{"id":"2","label":"no"}]`,
				"status": "withdrawn", "created_at": baseTime,
				"withdrawn_at": baseTime.Add(2 * time.Minute), "withdrawn_reason": "Plan changed",
			},
			{ // dismissed decision version paired with an outcome=dismiss answer row (ptone/scion#8213)
				"id": "dc000000-0000-0000-0000-000000000004", "project_id": projectID,
				"conversation_id": conversationID, "message_id": messageID, "position": 3,
				"asker_agent_id": agentID, "asker_agent_name": "worker",
				"key": "D-DSM", "key_norm": "d-dsm", "key_source": "agent", "version": 1,
				"question": "Stale approval check?", "choices": `[{"id":"1","label":"yes"},{"id":"2","label":"no"}]`,
				"status": "dismissed", "created_at": baseTime,
				"dismissed_at": baseTime.Add(6 * time.Minute),
			},
			{ // decision with allow_other options answered with free-form text (ptone/scion#8152)
				"id": "dc000000-0000-0000-0000-000000000005", "project_id": projectID,
				"conversation_id": conversationID, "message_id": messageID, "position": 4,
				"asker_agent_id": agentID, "asker_agent_name": "worker",
				"key": "region", "key_norm": "region", "key_source": "agent", "version": 1,
				"question": "Which region for the canary?", "choices": `[{"id":"1","label":"us-central1"}]`,
				"allow_other": true, "other_label": "Another region",
				"other_description": "Any GCP region code", "other_placeholder": "e.g. europe-west4",
				"status": "decided", "created_at": baseTime, "decided_at": baseTime.Add(3 * time.Minute),
			},
		}},
		{Table: "decision_answers", Rows: []row{
			{ // a direct answer recorded from the web session
				"id": "da000000-0000-0000-0000-000000000001", "decision_row_id": "dc000000-0000-0000-0000-000000000002",
				"project_id": projectID, "asker_agent_id": agentID, "key": "1", "version": 2,
				"question_text": "Ship the feature now? — café ☕", "choice_id": "2", "choice_label": "no — später",
				"answered_by_user_id": userID, "answered_by_name": "Alice", "answered_by_email": "alice@example.com",
				"provenance": "direct", "outcome": "answer", "surface": "native",
				"response_message_id": messageID, "idempotency_key": "web-1", "created_at": baseTime.Add(time.Minute),
				"batch_id": "ba000000-0000-0000-0000-000000000001", "matched_default": false,
			},
			{ // a dismissal recorded from the Decisions page (ptone/scion#8213)
				"id": "da000000-0000-0000-0000-000000000002", "decision_row_id": "dc000000-0000-0000-0000-000000000004",
				"project_id": projectID, "asker_agent_id": agentID, "key": "D-DSM", "version": 1,
				"question_text": "Stale approval check?", "choice_id": "$dismissed", "choice_label": "Dismissed",
				"answered_by_user_id": userID, "answered_by_name": "Alice", "answered_by_email": "alice@example.com",
				"provenance": "direct", "outcome": "dismiss", "dismiss_reason": "Already handled out of band",
				"surface": "decisions_page", "response_message_id": messageID, "created_at": baseTime.Add(6 * time.Minute),
				"batch_id": "ba000000-0000-0000-0000-000000000002", "matched_default": false,
			},
			{ // a direct Other free-form answer (ptone/scion#8152)
				"id": "da000000-0000-0000-0000-000000000003", "decision_row_id": "dc000000-0000-0000-0000-000000000005",
				"project_id": projectID, "asker_agent_id": agentID, "key": "region", "version": 1,
				"question_text": "Which region for the canary?", "choice_id": "$other", "choice_label": "Another region",
				"other_text":          "europe-west4 canary",
				"answered_by_user_id": userID, "answered_by_name": "Alice", "answered_by_email": "alice@example.com",
				"provenance": "direct", "outcome": "answer", "surface": "native",
				"response_message_id": messageID, "idempotency_key": "web-other-1", "created_at": baseTime.Add(3 * time.Minute),
				"matched_default": false,
			},
		}},
		// ---- Project Desktops ----
		{Table: "desktops", Rows: []row{
			{
				"id": "de500000-0000-0000-0000-000000000001", "project_id": projectID, "name": "design-desktop",
				"status": "running", "broker_id": brokerID, "target_id": "display-0",
				"allocation_id":      "de5a0000-0000-0000-0000-000000000001",
				"session_generation": 2, "control_generation": 3,
				"active_operator_id": userID, "active_operator_kind": "human",
				"pending_operator_id": "", "pending_operator_kind": "",
				"control_paused": false, "capacity_released": false, "created_by_id": userID,
				"incarnation": 1, "operation_id": "de0b0000-0000-0000-0000-000000000001", "revision": 3,
				"dispatch_state": "confirmed", "quarantined": false, "quarantine_reason": "",
				"created_at": baseTime, "updated_at": baseTime.Add(time.Minute),
			},
		}},
		{Table: "desktop_create_intents", Rows: []row{
			{
				"id": "de0b0000-0000-0000-0000-000000000001", "project_id": projectID,
				"caller_kind": "human", "caller_id": userID, "request_id": "fixture-request-1",
				"params_hash": "0000000000000000000000000000000000000000000000000000000000000001",
				"params_json": `{"name":"design-desktop","broker_id":""}`,
				"desktop_id":  "de500000-0000-0000-0000-000000000001", "allocation_id": "de5a0000-0000-0000-0000-000000000001",
				"incarnation": 1, "broker_id": brokerID, "target_id": "display-0",
				"desired_state": "running", "capacity_intent": `{"kind":"desktop","resource_id":"de500000-0000-0000-0000-000000000001"}`,
				"failure_code": "", "failure_status": 0,
				"created_at": baseTime, "updated_at": baseTime.Add(time.Minute),
			},
		}},
		{Table: "desktop_guest_bindings", Rows: []row{
			{
				"id": "de5c0000-0000-0000-0000-000000000001", "project_id": projectID,
				"desktop_id": "de500000-0000-0000-0000-000000000001", "allocation_id": "de5a0000-0000-0000-0000-000000000001",
				"incarnation": 1, "operation_id": "de0b0000-0000-0000-0000-000000000001", "broker_id": brokerID,
				"scope": "desktop.guest.conduit", "state": "redeemed",
				"bootstrap_hash": "", "bootstrap_expires_at": baseTime.Add(15 * time.Minute),
				"token_hash": "0000000000000000000000000000000000000000000000000000000000000002", "token_expires_at": baseTime.Add(10 * time.Minute),
				"session_id": "de5d0000-0000-0000-0000-000000000001", "connection_epoch": 1,
				"redeemed_at": baseTime.Add(time.Minute), "revoke_reason": "", "revision": 3,
				"created_at": baseTime, "updated_at": baseTime.Add(time.Minute),
			},
		}},
		{Table: "desktop_participants", Rows: []row{
			{
				"id": "de5b0000-0000-0000-0000-000000000001", "desktop_id": "de500000-0000-0000-0000-000000000001",
				"principal_id": userID, "principal_kind": "human", "role": "owner", "grant_source": "direct",
				"created_at": baseTime, "updated_at": baseTime,
			},
			{
				"id": "de5b0000-0000-0000-0000-000000000002", "desktop_id": "de500000-0000-0000-0000-000000000001",
				"principal_id": agentID, "principal_kind": "agent", "role": "viewer", "grant_source": "direct",
				"created_at": baseTime, "updated_at": baseTime,
			},
		}},
		{Table: "decision_key_counters", Rows: []row{
			{"agent_id": agentID, "next": 2},
		}},
		{Table: "decision_facet_entries", Rows: []row{
			{
				"id": "df000000-0000-0000-0000-000000000001", "project_id": projectID,
				"chat_key": "topic-fixture", "kind": "asker", "actor_id": agentID,
				"name": "worker", "email": "", "latest_at": baseTime, "ref_count": 5,
			},
			{
				"id": "df000000-0000-0000-0000-000000000002", "project_id": projectID,
				"chat_key": "topic-fixture", "kind": "answerer", "actor_id": userID,
				"name": "Alice", "email": "alice@example.com", "latest_at": baseTime.Add(6 * time.Minute), "ref_count": 3,
			},
		}},
		// ---- Agent-to-human secret requests ----
		{Table: "secret_requests", Rows: []row{
			{
				"id": "5f000000-0000-0000-0000-000000000001", "project_id": projectID,
				"agent_id": agentID, "agent_name": "worker",
				"key": "GITHUB_TOKEN", "key_norm": "GITHUB_TOKEN", "version": 1,
				"description": "Token for pushing branch updates", "secret_type": "environment",
				"target": "GITHUB_TOKEN", "message_id": messageID, "position": 0, "intro_length": 0,
				"conversation_id": conversationID, "chat_key": "dm:agent:" + agentID + ":user:" + userID,
				"status": "fulfilled", "resolved_by_user_id": userID, "resolved_by_name": "Alice",
				"resolved_by_email": "alice@example.com", "surface": "standalone_page",
				"idempotency_key": "sr-fulfill-1", "response_message_id": messageID,
				"secret_version": 1, "created_at": baseTime,
				"expires_at": baseTime.Add(7 * 24 * time.Hour), "resolved_at": baseTime.Add(2 * time.Minute),
			},
			{
				"id": "5f000000-0000-0000-0000-000000000002", "project_id": projectID,
				"agent_id": agentID, "agent_name": "worker",
				"key": "DEPLOY_KEY", "key_norm": "DEPLOY_KEY", "version": 1,
				"description": "SSH key for staging", "secret_type": "file",
				"target": "~/.ssh/deploy_key", "message_id": messageID, "position": 1, "intro_length": 0,
				"conversation_id": conversationID, "chat_key": "dm:agent:" + agentID + ":user:" + userID,
				"status": "pending", "created_at": baseTime,
				"expires_at": baseTime.Add(7 * 24 * time.Hour),
			},
		}},
		// ---- Agent-to-human command requests and runs (ptone/scion#9281) ----
		{Table: "command_requests", Rows: []row{
			{
				"id": "c1000000-0000-0000-0000-000000000001", "project_id": projectID,
				"agent_id": agentID, "agent_name": "worker",
				"key": "check-status", "key_norm": "check-status", "version": 1,
				"description": "Check repository status", "script": "git status --short",
				"workdir": "/workspace", "timeout_s": 600, "share_output_requested": false,
				"command_sha256":   "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				"approver_user_id": userID, "message_id": messageID, "intro_length": 0,
				"conversation_id": conversationID, "chat_key": "dm:agent:" + agentID + ":user:" + userID,
				"status": "approved", "resolved_by_user_id": userID, "resolved_by_name": "Alice",
				"resolved_by_email": "alice@example.com", "resolved_at": baseTime.Add(2 * time.Minute),
				"surface": "cli", "idempotency_key": "cr-approve-1",
				"created_at": baseTime, "expires_at": baseTime.Add(24 * time.Hour),
			},
			{
				"id": "c1000000-0000-0000-0000-000000000002", "project_id": projectID,
				"agent_id": agentID, "agent_name": "worker",
				"key": "run-tests", "key_norm": "run-tests", "version": 1,
				"description": "Run unit tests", "script": "go test ./...",
				"workdir": "/workspace", "timeout_s": 600, "share_output_requested": false,
				"command_sha256":   "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
				"approver_user_id": userID, "message_id": messageID, "intro_length": 0,
				"conversation_id": conversationID, "chat_key": "dm:agent:" + agentID + ":user:" + userID,
				"status": "pending", "created_at": baseTime, "expires_at": baseTime.Add(24 * time.Hour),
			},
		}},
		{Table: "command_runs", Rows: []row{
			{
				"id": "c2000000-0000-0000-0000-000000000001", "request_id": "c1000000-0000-0000-0000-000000000001",
				"command_sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				"script_len":     18, "approver_user_id": userID,
				"exec_agent_id": agentID, "exec_project_id": projectID,
				"launch_id": "launch-fixture-1", "status": "succeeded", "reason": "",
				"wake": "none", "share_output": false, "timeout_s": 600,
				"capture_mode": "tail", "workdir": "/workspace",
				"exit_code": 0, "duration_ms": int64(250), "output_bytes": int64(0),
				"output_status":        "captured",
				"not_after":            baseTime.Add(12 * time.Minute),
				"lease_until":          baseTime.Add(14 * time.Minute),
				"last_polled_at":       baseTime.Add(2*time.Minute + time.Second),
				"created_at":           baseTime.Add(2 * time.Minute),
				"dispatched_at":        baseTime.Add(2 * time.Minute),
				"finished_at":          baseTime.Add(2*time.Minute + time.Second),
				"outcome_delivered_at": baseTime.Add(2*time.Minute + 2*time.Second),
				"outcome_message_id":   messageID,
			},
		}},

		// ---- Schedules ----
		{Table: "schedules", Rows: []row{
			{
				"id": "5c000000-0000-0000-0000-000000000001", "project_id": projectID,
				"name": "nightly", "cron_expr": "0 0 * * *", "event_type": "dispatch_agent",
				"payload": nestedConfigJSON, "status": "active", "next_run_at": baseTime.Add(24 * time.Hour),
				"created_at": baseTime, "updated_at": baseTime,
			},
		}},
		{Table: "scheduled_events", Rows: []row{
			{
				"id": "5e000000-0000-0000-0000-000000000001", "project_id": projectID,
				"event_type": "dispatch_agent", "fire_at": baseTime.Add(time.Hour),
				"payload": `{"task":"run"}`, "status": "pending", "created_at": baseTime,
			},
			{
				"id": "5e000000-0000-0000-0000-000000000002", "project_id": projectID,
				"event_type": "exec", "fire_at": baseTime.Add(-time.Hour), "fired_at": baseTime.Add(-time.Hour),
				"payload": `{"agentId":"` + agentID + `","command":["true"]}`, "status": "fired", "created_at": baseTime,
			},
		}},
		// One admitted, finished exec run of the fired exec event above
		// (ptone/scion#7883); event_id references scheduled_events.
		{Table: "scheduled_exec_runs", Rows: []row{
			{
				"id": "5f000000-0000-0000-0000-000000000001", "event_id": "5e000000-0000-0000-0000-000000000002",
				"project_id": projectID, "target_agent_id": agentID,
				"initiator_principal_kind": "user", "initiator_principal_id": userID,
				"initiator_credential_kind": "session", "initiator_credential_id": "",
				"authorization_revision": 1, "executor_kind": "scheduler",
				"executor_id":    "scheduled_event:5e000000-0000-0000-0000-000000000002",
				"command_sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				"argc":           1, "timeout_seconds": 60,
				"started_at": baseTime.Add(-time.Hour), "not_after": baseTime.Add(-time.Hour + time.Minute),
				"lease_until": baseTime.Add(-time.Hour + 3*time.Minute), "finished_at": baseTime.Add(-time.Hour + time.Second),
				"last_polled_at": baseTime.Add(-time.Hour), "poll_seq": int64(1),
				"outcome": "ok", "exit_code": 0, "duration_ms": 1000, "output_bytes": 11,
				"capture_mode": "json", "output_status": "captured",
				"runtime": "docker", "launch_id": "",
			},
		}},
		// Bounded captured output for the finished exec run above
		// (ptone/scion#8961); run_id matches scheduled_exec_runs.event_id.
		{Table: "exec_run_outputs", Rows: []row{
			{
				"run_id":       "5e000000-0000-0000-0000-000000000002",
				"owner_kind":   "scheduled_exec",
				"project_id":   projectID,
				"capture_mode": "json",
				"content":      []byte(`{"ok":true}`),
				"created_at":   baseTime.Add(-time.Hour + time.Second),
			},
		}},
		// Persisted per-agent recovery-sweep turn cursor (ptone/scion#8096).
		{Table: "scheduled_exec_poll_cursors", Rows: []row{
			{
				"id":              "5f100000-0000-0000-0000-000000000001",
				"target_agent_id": agentID,
				"turn_seq":        int64(1),
				"last_polled_at":  baseTime.Add(-time.Hour),
			},
		}},
		{Table: "lifecycle_hooks", Rows: []row{
			{
				"id": "1f000000-0000-0000-0000-000000000001", "name": "Notify Running",
				"scope_type": "project", "scope_id": projectID, "selector": `{"template":"claude"}`,
				"trigger": "running", "action": `{"type":"webhook","url":"https://example.com/hook"}`,
				"enabled": true, "created_by": userID, "created_at": baseTime, "updated_at": baseTime,
			},
		}},
		{Table: "lifecycle_hook_agent_phases", Rows: []row{
			{
				"agent_id": agentID, "last_phase": "running", "updated_at": baseTime,
			},
		}},

		// ---- Access control: allow list / invites / tokens ----
		{Table: "allow_list", Rows: []row{
			{
				"id": "a1000000-0000-0000-0000-000000000001", "email": "invited@example.com",
				"note": "early access", "added_by": userID, "created": baseTime,
			},
		}},
		{Table: "invite_codes", Rows: []row{
			{
				"id": "1c000000-0000-0000-0000-000000000001", "code_hash": "hash_of_code",
				"code_prefix": "scion_in", "max_uses": 5, "use_count": 1,
				"expires_at": baseTime.Add(48 * time.Hour), "created_by": userID, "created": baseTime,
			},
		}},
		{Table: "user_access_tokens", Rows: []row{
			{
				"id": "0a000000-0000-0000-0000-000000000001", "user_id": userID, "name": "ci-token",
				"prefix": "scion_pat_ab", "key_hash": "tokenhash", "project_id": projectID,
				"scopes": `["agent:read","agent:list"]`, "created_at": baseTime,
			},
		}},
		{Table: "mcp_oauth_clients", Rows: []row{
			{
				"id": "0b000000-0000-0000-0000-000000000001", "client_id": "scion_dcr_fixture",
				"client_name": "Fixture MCP Client", "redirect_uris": `["http://127.0.0.1/callback"]`,
				"registration_ip_hash": "iphash", "created_at": baseTime,
				"expires_at": baseTime.Add(30 * 24 * time.Hour),
			},
		}},
		{Table: "mcp_oauth_auth_requests", Rows: []row{
			{
				"id": "0b000000-0000-0000-0000-000000000002", "client_id": "scion-mcp-fixture",
				"client_name": "Fixture MCP Client", "client_kind": "static",
				"redirect_uri": "http://127.0.0.1:8080/callback", "code_challenge": "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
				"resource": "https://mcp.example.com/mcp", "scopes": `["mcp:messaging"]`,
				"state": "fixture-state", "expires_at": baseTime.Add(10 * time.Minute), "created_at": baseTime,
			},
		}},
		{Table: "mcp_oauth_grants", Rows: []row{
			{
				"id": "0b000000-0000-0000-0000-000000000003", "user_id": userID,
				"client_id": "scion-mcp-fixture", "client_name": "Fixture MCP Client",
				"client_kind": "static", "resource": "https://mcp.example.com/mcp",
				"boundary_kind": "project", "project_id": projectID,
				"scopes": `["mcp:messaging"]`, "ceiling_version": 1,
				"ceiling_permission_ids": `["project:read","agent:list"]`,
				"revoked":                false, "created_at": baseTime, "updated_at": baseTime,
			},
		}},
		{Table: "mcp_oauth_auth_codes", Rows: []row{
			{
				"id": "0b000000-0000-0000-0000-000000000004", "code_hash": "oauthcodehash",
				"grant_id": "0b000000-0000-0000-0000-000000000003", "user_id": userID,
				"client_id": "scion-mcp-fixture", "redirect_uri": "http://127.0.0.1:8080/callback",
				"code_challenge": "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
				"resource":       "https://mcp.example.com/mcp", "scopes": `["mcp:messaging"]`,
				"expires_at": baseTime.Add(time.Minute), "created_at": baseTime,
			},
		}},
		{Table: "mcp_oauth_access_tokens", Rows: []row{
			{
				"id": "0b000000-0000-0000-0000-000000000005", "grant_id": "0b000000-0000-0000-0000-000000000003",
				"user_id": userID, "client_id": "scion-mcp-fixture",
				"key_hash": "oauthtokenhash", "prefix": "scion_oat_ab",
				"resource": "https://mcp.example.com/mcp", "boundary_kind": "project",
				"project_id": projectID, "scopes": `["mcp:messaging"]`,
				"ceiling_version": 1, "ceiling_permission_ids": `["project:read","agent:list"]`,
				"revoked": false, "expires_at": baseTime.Add(time.Hour), "created_at": baseTime,
			},
		}},
		{Table: "mcp_oauth_refresh_tokens", Rows: []row{
			{
				"id": "0b000000-0000-0000-0000-000000000006", "grant_id": "0b000000-0000-0000-0000-000000000003",
				"user_id": userID, "client_id": "scion-mcp-fixture",
				"token_hash": "oauthrefreshhash", "resource": "https://mcp.example.com/mcp",
				"revoked": false, "expires_at": baseTime.Add(30 * 24 * time.Hour), "created_at": baseTime,
			},
		}},
		{Table: "scim_tokens", Rows: []row{
			{
				"id": "5c100000-0000-0000-0000-000000000001", "name": "fixture-idp-token",
				"prefix": "scion_scim_ab", "key_hash": "scimtokenhash", "created_by": userID,
				"created": baseTime, "expires_at": baseTime.Add(90 * 24 * time.Hour), "revoked": false,
			},
		}},
		{Table: "project_workspace_migration", Rows: []row{
			{
				"id": "5d000000-0000-0000-0000-000000000001", "project_id": projectID,
				"from_mode": "shared-plain", "to_mode": "clone-per-agent",
				"git_remote": "github.com/org/repo", "default_branch": "main",
				"preserve_as": "orig-workspace", "state": "completed", "step": "completed",
				"reincarnate_scope": "none", "initiator_id": userID,
				"created_at": baseTime, "updated_at": baseTime, "completed_at": baseTime,
			},
		}},
		{Table: "api_keys", Rows: []row{
			{ // NULL expires_at / last_used optionals
				"id": "a9000000-0000-0000-0000-000000000001", "user_id": userID, "name": "legacy-key",
				"prefix": "scion_ak", "key_hash": "apikeyhash", "scopes": `["read"]`, "created_at": baseTime,
			},
		}},
		{Table: "skill_registries", Rows: []row{
			{
				"id": "53000000-0000-0000-0000-000000000001", "name": "builtin",
				"endpoint": "https://skills.example.com", "description": "Built-in registry",
				"type": "hub", "trust_level": "trusted", "status": "active",
			},
		}},
		{Table: "skills", Rows: []row{
			{
				"id": "54000000-0000-0000-0000-000000000001", "name": "Reviewer",
				"slug": "reviewer", "description": "Review code", "tags": `["code","review"]`,
				"scope": "global", "status": "active",
			},
		}},
		{Table: "skill_versions", Rows: []row{
			{
				"id":       "55000000-0000-0000-0000-000000000001",
				"skill_id": "54000000-0000-0000-0000-000000000001", "version": "1.0.0",
				"status": "published", "content_hash": "sha256:fixture",
			},
		}},

		// ---- GCP / GitHub identity ----
		{Table: "gcp_service_accounts", Rows: []row{
			{
				"id": "9c000000-0000-0000-0000-000000000001", "scope": "project", "scope_id": projectID,
				"email": "agent-worker@example.iam.gserviceaccount.com", "project_id": "gcp-proj-123",
				"display_name": "Worker SA", "default_scopes": `["https://www.googleapis.com/auth/cloud-platform"]`,
				"created_by": userID, "created_at": baseTime, "managed": true,
			},
		}},
		{Table: "github_installations", Rows: []row{
			{
				"installation_id": int64(987654), "account_login": "example-org",
				"account_type": "Organization", "app_id": int64(112233),
				"repositories":    `["example/platform","example/infra"]`,
				"trigger_routing": `{"example/platform":{"primary_project_id":"` + projectID + `","set_by":"` + userID + `","set_at":"2026-01-15T10:00:00Z"}}`,
				"status":          "active",
				"created_at":      baseTime, "updated_at": baseTime,
			},
		}},
		{Table: "jira_service_accounts", Rows: []row{
			{
				"id":                   "9d000000-0000-0000-0000-000000000001",
				"name":                 "eng-agents",
				"client_id":            "fixture-oauth-client-id",
				"account_id":           "712020:fixture-asa-account",
				"display_name":         "Eng Agents Bot",
				"granted_scopes":       `["read:jira-work","write:jira-work","read:jira-user"]`,
				"mcp_key_present":      true,
				"mcp_read_key_present": true,
				"mcp_key_set_at":       baseTime,
				"mcp_read_key_set_at":  baseTime,
				"status":               `{"state":"ok","checked_at":"2026-01-15T10:00:00Z","mcp_ok":true,"mcp_read_ok":true}`,
				"created_by":           userID,
				"created":              baseTime,
				"updated":              baseTime,
			},
		}},
		{Table: "jira_project_links", Rows: []row{
			{
				"id":                 projectID,
				"project_id":         projectID,
				"service_account_id": "9d000000-0000-0000-0000-000000000001",
				"access_level":       "read_write",
				"triggers_enabled":   false,
				"status":             `{"state":"ok","checked_at":"2026-01-15T10:00:00Z"}`,
				"created_by":         userID,
				"created":            baseTime,
				"updated":            baseTime,
			},
		}},
		{Table: "jira_project_bindings", Rows: []row{
			{
				"id":                          "9e000000-0000-0000-0000-000000000001",
				"project_id":                  projectID,
				"cloud_id":                    "a1b2c3d4-0000-4000-8000-000000000001",
				"jira_project_id":             "10001",
				"jira_project_key":            "ENG",
				"verified_at":                 baseTime,
				"verified_service_account_id": "9d000000-0000-0000-0000-000000000001",
				"last_error_code":             nil,
				"checked_at":                  baseTime,
				"created_by":                  userID,
				"created":                     baseTime,
			},
		}},

		// ---- MCP Client Auth ----
		{Table: "mcp_auth_attempts", Rows: []row{
			{
				"id":               "c4000000-0000-0000-0000-000000000001",
				"project_id":       projectID,
				"agent_id":         agentID,
				"owner_user_id":    userID,
				"server_name":      "auth-probe",
				"mode":             "login",
				"broker_id":        brokerID,
				"container_id":     "ctr-fixture-0001",
				"agent_generation": 1,
				"config_sha256":    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				"request_id":       "c4000000-0000-0000-0000-000000000002",
				"process_nonce":    "c4000000-0000-0000-0000-000000000003",
				"state":            "ready",
				"version":          int64(2),
				"broker_event_seq": int64(2),
				"callback_port":    3333,
				"created_at":       baseTime,
				"updated_at":       baseTime.Add(time.Minute),
				"expires_at":       baseTime.Add(5 * time.Minute),
				"terminal_at":      baseTime.Add(time.Minute),
				"verified_at":      baseTime.Add(time.Minute),
				"error_code":       nil,
			},
		}},

		// ---- Maintenance ----
		{Table: "maintenance_operations", Rows: []row{
			{
				"id": "0d000000-0000-0000-0000-000000000001", "key": "purge_deleted_agents",
				"title": "Purge Deleted Agents", "description": "remove soft-deleted agents",
				"category": "cleanup", "status": "pending", "created_at": baseTime,
				"metadata": `{"batchSize":100}`,
			},
		}},
		{Table: "maintenance_operation_runs", Rows: []row{
			{
				"id": "07000000-0000-0000-0000-000000000001", "operation_key": "purge_deleted_agents",
				"status": "completed", "started_at": baseTime, "completed_at": baseTime.Add(time.Minute),
				"started_by": userID, "result": `{"purged":3}`, "log": "done",
			},
		}},

		// ---- Hub settings / integrations ----
		{Table: "hub_settings", Rows: []row{
			{
				"id": "hs000000-0000-0000-0000-000000000001", "section": "access",
				"value": `{"allowList":true}`, "revision": int64(1), "origin": "seeded",
				"create_time": baseTime, "update_time": baseTime,
			},
		}},
		{Table: "broker_settings", Rows: []row{
			{ // exercises the non-NULL updated_by path; hub_settings above
				// already covers the NULL case for this same document shape.
				"id": "b5000000-0000-0000-0000-000000000001", "broker_id": brokerID,
				"value": `{"maxAgents":5}`, "revision": int64(1), "updated_by": userID,
				"create_time": baseTime, "update_time": baseTime,
			},
		}},
		{Table: "launch_reaper_states", Rows: []row{
			{ // the single row the launch reaper reads/writes (id is fixed:
				// launchReaperStateID in pkg/store/entadapter/launch_reaper.go);
				// populated ok_at/armed_since exercise the non-NULL path, the
				// nil-means-disarmed NULL path is exercised by production code
				// creating the row with both unset on its first tick.
				"id": "agent-launch-reaper", "ok_at": baseTime, "armed_since": baseTime.Add(-time.Hour),
			},
		}},
		{Table: "integration_configs", Rows: []row{
			{
				"id": "ic000000-0000-0000-0000-000000000001", "integration": "github",
				"config": `{"appId":112233}`, "enabled": true,
				"create_time": baseTime, "update_time": baseTime,
			},
		}},
		{Table: "integration_updates", Rows: []row{
			{
				"id": "iu000000-0000-0000-0000-000000000001", "integration": "github",
				"state": "completed", "new_version": "2.0.0", "requested_by": userID,
				"create_time": baseTime, "update_time": baseTime,
			},
		}},

		// ---- Project pre-start hooks ----
		{Table: "project_pre_start_hooks", Rows: []row{
			{
				"id": "ph000000-0000-0000-0000-000000000001", "project_id": projectID,
				"name": "env-setup", "slug": "env-setup",
				"script":     "#!/bin/sh\necho 'pre-start hook running'",
				"status":     "active",
				"created_by": userID,
				"created_at": baseTime, "updated_at": baseTime,
			},
		}},

		// ---- Skill injections ----
		{Table: "skill_injections", Rows: []row{
			{
				"id":    "si000000-0000-0000-0000-000000000001",
				"scope": "project", "scope_id": projectID,
				"skill_uri": "registry:reviewer@1.0.0",
				"optional":  false, "sort_order": 0,
				"created_at": baseTime, "created_by": userID,
			},
		}},

		// ---- Agent credentials ----
		{Table: "agent_credentials", Rows: []row{
			{
				"id": "ac000000-0000-0000-0000-000000000001", "agent_id": agentID,
				"project_id": projectID, "token_jti_hash": "sha256:fixture-jti-hash",
				"issued_at": baseTime, "expires_at": baseTime.Add(24 * time.Hour),
			},
		}},

		// ---- Agent delegation grants and delegated credentials ----
		{Table: "agent_delegation_grants", Rows: []row{
			{ // active hub-bounded grant; optional fields left NULL
				"id": "ae000000-0000-0000-0000-000000000001", "agent_id": agentID,
				"agent_project_id": projectID, "agent_generation": 0, "agent_state_version": 1,
				"issuer_user_id": userID, "boundary_kind": "hub",
				"ceiling_version": 1, "ceiling_permission_ids": `["agent.read"]`,
				"name": "fixture-hub-grant", "allow_subdelegation": false, "depth": 0,
				"max_credential_ttl_seconds": 900, "expires_at": baseTime.Add(7 * 24 * time.Hour),
				"created": baseTime, "issuance_audit_id": "ae100000-0000-0000-0000-000000000001",
			},
			{ // revoked project-bounded grant with every optional field set
				"id": "ae000000-0000-0000-0000-000000000002", "agent_id": agentID,
				"agent_project_id": projectID, "agent_generation": 2, "agent_state_version": 7,
				"issuer_user_id": userID, "boundary_kind": "project", "boundary_project_id": projectID,
				"ceiling_version": 1, "ceiling_permission_ids": `["agent.read"]`,
				"name": "fixture-project-grant", "purpose": "nightly report 📊",
				"labels": unicodeJSON, "allow_subdelegation": false, "depth": 0,
				"max_credential_ttl_seconds": 3600, "expires_at": baseTime.Add(30 * 24 * time.Hour),
				"created": baseTime, "last_exchanged_at": baseTime.Add(time.Hour),
				"revoked_at": baseTime.Add(2 * time.Hour), "revoked_by": userID, "revoke_reason": "test",
				"issuance_audit_id":   "ae100000-0000-0000-0000-000000000002",
				"revocation_audit_id": "ae100000-0000-0000-0000-000000000003",
			},
		}},
		{Table: "agent_delegated_credentials", Rows: []row{
			{
				"id": "af000000-0000-0000-0000-000000000001", "grant_id": "ae000000-0000-0000-0000-000000000001",
				"agent_id": agentID, "key_hash": "sha256:fixture-delegated-key-hash", "prefix": "scion_adt_",
				"audience": "scion-hub", "ceiling_permission_ids": `["agent.read"]`,
				"exchange_agent_credential_id": "ac000000-0000-0000-0000-000000000001",
				"issued_at":                    baseTime, "expires_at": baseTime.Add(15 * time.Minute),
			},
		}},

		// ---- Agent holds ----
		{Table: "agent_holds", Rows: []row{
			{ // active hold
				"id": "ad000000-0000-0000-0000-000000000001", "agent_id": agentID,
				"project_id": projectID, "cause": "owner_access_ended",
				"root_principal_type": "user", "root_principal_id": userID,
				"trigger": "member_remove", "actor_kind": "user", "actor_id": userID,
				"correlation_id": "fixture-agent-hold-active", "created_at": baseTime,
			},
			{ // cleared hold kept as history
				"id": "ad000000-0000-0000-0000-000000000002", "agent_id": agentID,
				"project_id": projectID, "cause": "owner_access_ended",
				"root_principal_type": "user", "root_principal_id": userID,
				"trigger": "member_role_change", "actor_kind": "user", "actor_id": userID,
				"correlation_id": "fixture-agent-hold-cleared",
				"created_at":     baseTime.Add(-time.Hour), "cleared_at": baseTime.Add(-time.Minute),
				"cleared_by_kind": "user", "cleared_by_id": userID,
				"clear_reason": "access restored",
			},
		}},

		// ---- Membership loss checks ----
		{Table: "membership_loss_checks", Rows: []row{
			{
				"id": "ae000000-0000-0000-0000-000000000001", "user_id": userID,
				"project_id": projectID, "trigger": "member_remove",
				"actor_kind": "user", "actor_id": userID,
				"correlation_id": "fixture-membership-loss-check",
				"created_at":     baseTime, "attempts": 0, "last_error": "",
			},
		}},

		// ---- Agent reincarnations ----
		{Table: "agent_reincarnations", Rows: []row{
			{ // completed record with both config snapshots
				"id": "ar000000-0000-0000-0000-000000000001", "agent_id": agentID,
				"from_generation": 1, "to_generation": 2,
				"requested_by": userID, "requested_at": baseTime,
				"updated_at": baseTime, "completed_at": baseTime.Add(time.Minute),
				"state": "completed", "error": "",
				"previous_applied_config": nestedConfigJSON,
				"new_applied_config":      nestedConfigJSON,
				"handoff":                 "handoff notes: naïve café 北京 🚀",
			},
		}},

		// ---- Agent lifecycle event sequencing and outbox (WP1) ----
		{Table: "agent_lifecycle_cursors", Rows: []row{
			{
				"agent_id": agentID, "project_id": projectID,
				"transition_revision": 3, "metadata_revision": 2,
				"metadata_digest": strings.Repeat("d", 64), "last_fingerprint": strings.Repeat("f", 64),
				"last_deleted": false, "open_run": "", "open_run_generation": "",
				"open_run_metadata_revision": 0, "pending_run_change_at": nil,
				"reincarnation_base_run_id": "", "pending_adopted_from": "",
				"pending_adopted_at": nil, "pending_adoption_source": "", "pending_adopted_to": "",
				"creator_principal_type": "user", "creator_principal_id": userID,
				"requested_template": "claude",
				"updated_at":         baseTime,
				// Persistent run attribution (WP1 attribution design v2.8):
				// a clear cursor whose stamp equals updated_at.
				"attribution_state": "clear", "attribution_stamp": baseTime,
				"last_run": "", "last_generation": "1",
				"attributed_run": "", "attributed_generation": "",
				"quarantined_runs": "", "quarantine_mode": "complete",
				"reincarnation_mint_run": "", "untrusted_open_run": "",
				"untrusted_open_run_generation": "", "untrusted_open_run_rev": 0,
			},
		}},
		{Table: "agent_lifecycle_outbox", Rows: []row{
			{
				"seq": 1, "event_id": "e1000000-0000-4000-8000-000000000001", "agent_id": agentID,
				"transition_revision": 1,
				"payload":             `{"schema_version":1,"event_type":"agent.lifecycle","event_id":"e1000000-0000-4000-8000-000000000001","transition":"created","metadata":{"name":"naïve café 北京 🚀","labels":[]}}`,
				"created_at":          baseTime, "attempts": 2, "permanent_failures": 0,
				"next_attempt_at": baseTime.Add(time.Minute), "lease_owner": "", "lease_until": nil,
				"last_error": "unavailable: fixture",
			},
		}},

		// ---- Agent runtime observations (start claims) ----
		{Table: "agent_recoveries", Rows: []row{
			{
				"id": agentID, "broker_id": brokerID, "observed_state": "absent",
				"observed_target": "docker", "observed_at": baseTime,
				"first_absent_at": baseTime, "observed_in_flight": false,
			},
		}},

		// ---- Broker per-target complete inventory times ----
		{Table: "broker_target_inventories", Rows: []row{
			{
				"id": "bt000000-0000-0000-0000-000000000001", "broker_id": brokerID,
				"target": "docker", "last_complete_inventory_at": baseTime,
			},
		}},

		// ---- Agent session metrics ----
		{Table: "agent_session_metrics", Rows: []row{
			{
				"id": "sm000000-0000-0000-0000-000000000001", "agent_id": agentID,
				"grove_id": projectID, "session_id": "session-1",
				"started_at": baseTime, "status": "completed",
				"turn_count": 5,
				"created_at": baseTime,
			},
		}},

		// ---- Chat link codes ----
		{Table: "chat_link_codes", Rows: []row{
			{
				"id":        "cl000000-0000-0000-0000-000000000001",
				"code_hash": "sha256:fixture-link-code", "user_identifier": "alice@example.com",
				"provider": "telegram", "status": "pending",
				"expires_at": baseTime.Add(24 * time.Hour), "created_at": baseTime,
			},
		}},

		// ---- Conversations & participants ----
		{Table: "conversations", Rows: []row{
			{
				"id": conversationID, "project_id": projectID,
				"kind": "direct", "surface": "native",
				"drift_state": "active", "last_activity_at": baseTime, "created_at": baseTime,
			},
			{ // a group conversation (thread), the only kind a thread group holds
				"id": groupConversationID, "project_id": projectID,
				"kind": "group", "surface": "native", "external_ref": "thread:fixture-release",
				"display_name": "release-notes",
				"drift_state":  "active", "last_activity_at": baseTime, "created_at": baseTime,
			},
		}},
		{Table: "conversation_participants", Rows: []row{
			{
				"id":              "cp000000-0000-0000-0000-000000000001",
				"conversation_id": conversationID, "principal_kind": "user",
				"principal_id": userID, "role": "member", "joined_at": baseTime,
			},
		}},

		// ---- Thread groups (ptone/scion#4424) ----
		{Table: "thread_groups", Rows: []row{
			{ // non-ASCII name: name_key is store.ThreadGroupNameKey(name)
				"id": threadGroupID, "project_id": projectID,
				"name": "Équipe Release", "name_key": "équipe release",
				"created_by": userID, "created_by_kind": "user",
				"created_at": baseTime, "updated_at": baseTime,
			},
		}},
		{Table: "thread_group_members", Rows: []row{
			{
				"id":       "7b000000-0000-0000-0000-000000000001",
				"group_id": threadGroupID, "project_id": projectID,
				"conversation_id": groupConversationID,
				"added_by":        userID, "added_at": baseTime,
			},
		}},

		// ---- Delegation edges ----
		{Table: "delegation_edges", Rows: []row{
			{
				"id":             "de000000-0000-0000-0000-000000000001",
				"delegator_type": "user", "delegator_id": userID,
				"delegate_type": "agent", "delegate_id": agentID,
				"scope_type": "project", "scope_id": projectID,
				"role": "creator", "active": true, "grandfathered": false,
			},
		}},

		// ---- Agent service-account assignments ----
		{Table: "agent_service_account_assignments", Rows: []row{
			{
				"id":       "da000000-0000-0000-0000-000000000001",
				"agent_id": agentID, "project_id": projectID,
				"service_account_id": "sa-fixture", "origin": "create_explicit",
				"active": true,
			},
		}},

		// ---- Delegation adoptions (recognized edge; NULL original edge) ----
		{Table: "delegation_adoptions", Rows: []row{
			{
				"id":        "dd000000-0000-0000-0000-000000000001",
				"cohort_id": "dc000000-0000-0000-0000-000000000001",
				"origin":    "boot_migration", "policy_version": 1,
				"original_edge_id": nil,
				"adopted_edge_id":  "de000000-0000-0000-0000-000000000001",
				"delegate_id":      agentID,
				"delegator_type":   "user", "delegator_id": userID,
				"scope_id": projectID, "role": "creator", "depth": 1,
				"status": "recognized", "reason": "",
				"before_fingerprint": "", "after_summary": "",
				"actor_kind": "", "actor_id": "",
				"reverted_by_kind": "", "reverted_by_id": "", "revert_summary": "",
				"reverted_at": nil,
				"created":     baseTime, "updated": baseTime,
			},
		}},

		// ---- Limit definitions (must precede entitlement_bindings & usage_reservations) ----
		{Table: "limit_definitions", Rows: []row{
			{
				"id": limitDefID, "name": "fixture_max_agents",
				"resource_type": "agent", "unit": "count",
				"default_value": 100, "system": false,
				"created_at": baseTime, "updated_at": baseTime,
			},
		}},

		// ---- Entitlement bindings ----
		{Table: "entitlement_bindings", Rows: []row{
			{
				"id":                  "eb000000-0000-0000-0000-000000000001",
				"limit_definition_id": limitDefID,
				"subject_type":        "project", "subject_id": projectID,
				"scope_type": "project", "scope_id": projectID,
				"value": 50, "created_at": baseTime, "updated_at": baseTime,
			},
		}},

		// ---- GitHub resolution cache ----
		{Table: "github_resolution_cache", Rows: []row{
			{
				"id":           "gr000000-0000-0000-0000-000000000001",
				"cache_key":    "github:example/platform@main",
				"original_uri": "https://github.com/example/platform",
				"commit_sha":   "abc123def456", "file_entries": `["README.md","main.go"]`,
				"bundle_hash": "sha256:bundlehash", "token_scope": "public",
				"expires_at": baseTime.Add(24 * time.Hour), "create_time": baseTime,
			},
		}},

		// ---- Message addressees ----
		{Table: "message_addressees", Rows: []row{
			{
				"id":         "ma000000-0000-0000-0000-000000000001",
				"message_id": messageID, "principal_kind": "user",
				"principal_id": userID, "via": "direct", "delivery_state": "delivered",
			},
		}},

		// ---- Mutation audits ----
		{Table: "mutation_audits", Rows: []row{
			{
				"id": "mu000000-0000-0000-0000-000000000001", "timestamp": baseTime,
				"mutation_type": "create", "actor_principal_kind": "user",
				"actor_principal_id": userID, "target_type": "agent", "target_id": agentID,
			},
		}},

		// ---- Nonce cache ----
		{Table: "nonce_cache", Rows: []row{
			{
				"id":         "nc000000-0000-0000-0000-000000000001",
				"nonce":      "fixture-nonce-value",
				"expires_at": baseTime.Add(time.Hour), "created_at": baseTime,
			},
		}},

		// ---- Role definitions (must precede role_bindings) ----
		{Table: "role_definitions", Rows: []row{
			{
				"id": roleDefID, "name": "fixture-custom-role",
				"scope_type": "system", "permissions": `["agent.read","agent.list"]`,
				"system": false,
			},
			{ // the seeded project-visitor role: system, project scope, not
				// membership
				"id": visitorRoleDefID, "name": "project-visitor",
				"description": "Federated visitor who may message and list the project's agents; not a project member",
				"scope_type":  "project", "permissions": `["agent.list","agent.message","agent.read"]`,
				"system": true, "confers_membership": false,
			},
		}},

		// ---- Project visitor rules (must precede role_bindings and
		// project_visitor_exclusions) ----
		{Table: "project_visitor_rules", Rows: []row{
			{ // rule with a window and a creator
				"id": visitorRuleID, "project_id": projectID,
				"issuer": visitorIssuer, "domain": visitorDomain,
				"not_before": baseTime, "expires_at": baseTime.Add(30 * 24 * time.Hour),
				"created_by": userID, "created_at": baseTime,
			},
			{ // open window: NULL not_before, expires_at and created_by
				"id": minimalVisitorRuleID, "project_id": "11111111-1111-1111-1111-1111111111aa",
				"issuer": visitorIssuer, "domain": visitorDomain,
				"created_at": baseTime,
			},
		}},

		// ---- Role bindings ----
		{Table: "role_bindings", Rows: []row{
			{
				"id":                 "rb000000-0000-0000-0000-000000000001",
				"role_definition_id": roleDefID, "principal_type": "user",
				"principal_id": userID, "scope_type": "system",
				"created_by": "system",
			},
			{ // project-visitor binding created by visitorRuleID: it carries
				// the rule's ID and window
				"id":                 "a5b00000-0000-0000-0000-000000000001",
				"role_definition_id": visitorRoleDefID, "principal_type": "user",
				"principal_id": federatedUserID, "scope_type": "project",
				"scope_id": projectID, "source_rule_id": visitorRuleID,
				"not_before": baseTime, "expires_at": baseTime.Add(30 * 24 * time.Hour),
				"created_by": userID,
			},
		}},

		// ---- Project visitor exclusions: federatedUserID's binding from
		// minimalVisitorRuleID was revoked ----
		{Table: "project_visitor_exclusions", Rows: []row{
			{
				"id":      "f1e00000-0000-0000-0000-000000000001",
				"rule_id": minimalVisitorRuleID, "user_id": federatedUserID,
				"created_by": userID, "created_at": baseTime,
			},
		}},

		// ---- Usage reservations ----
		{Table: "usage_reservations", Rows: []row{
			{
				"id":                  "ur000000-0000-0000-0000-000000000001",
				"limit_definition_id": limitDefID,
				"subject_id":          projectID, "scope_type": "project", "scope_id": projectID,
				"resource_id": agentID, "reserved": 1, "created_at": baseTime,
			},
		}},

		// ---- Agent identity keys ----
		{Table: "agent_identity_keys", Rows: []row{
			{
				"id": "a1d00000-0000-0000-0000-000000000001", "project_id": projectID,
				"key": "worker", "agent_id": agentID,
			},
		}},

		// ---- Agent avatars ----
		{Table: "agent_avatars", Rows: []row{
			{
				"id": "a2a00000-0000-0000-0000-000000000001", "agent_id": agentID,
				"project_id": projectID, "family": "pocket-bots", "version": "1",
				"body": "pip", "palette": "jade", "source": "auto", "slot_rank": 0,
				"created_at": baseTime, "updated_at": baseTime,
			},
		}},

		// ---- Artifact build packs ----
		{Table: "artifact_build_pack_versions", Rows: []row{
			{
				"id": "ab900000-0000-0000-0000-000000000001", "scope_key": "hub",
				"project_id": nil, "pack_id": "fixture-build-pack",
				"version": "1.0.0", "title": "Fixture Build Pack",
				"kind": "html", "entry": "index.html",
				"digest":               "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				"canonical_descriptor": `{"entry":"index.html","id":"fixture-build-pack","kind":"html","schemaVersion":1,"title":"Fixture Build Pack","version":"1.0.0"}`,
				"archive_bytes":        []byte{0x1f, 0x8b, 0x08, 0x00},
				"installed_by":         userID, "installed_at": baseTime, "retired_at": nil,
			},
		}},

		// ---- Avatar packs ----
		{Table: "avatar_packs", Rows: []row{
			{
				"id": "a2b00000-0000-0000-0000-000000000001", "pack_id": "fixture-pack",
				"content_version": "1.0.0", "format_version": 1, "kind": "family",
				"display_name": "Fixture Pack", "author": "Scion", "license": "Apache-2.0",
				"description": "Fixture avatar pack", "content_hash": "deadbeef",
				"manifest_json": `{"format_version":1,"pack_id":"fixture-pack","content_version":"1.0.0"}`,
				"created_by":    userID, "created_at": baseTime, "updated_at": baseTime,
			},
		}},

		// ---- External identities ----
		{Table: "external_identities", Rows: []row{
			{ // NULL email exercises the optional/informational field
				"id":       "e1d00000-0000-0000-0000-000000000001",
				"provider": "fixture-provider", "issuer": "https://issuer.fixture.example",
				"subject": "fixture-subject-001", "user_id": userID,
				"email_verified": false, "hosted_domain": "", "display_name": "", "avatar_url": "",
				"is_primary": false, "last_login_at": nil,
				"created_at": baseTime, "updated_at": baseTime,
			},
		}},

		// ---- Multi-identity link challenges and user merges (ptone/scion#12661) ----
		{Table: "identity_link_challenges", Rows: []row{
			{
				"id":               "e1d10000-0000-0000-0000-000000000001",
				"state_hash":       "0000000000000000000000000000000000000000000000000000000000000001",
				"csrf_cookie_hash": "0000000000000000000000000000000000000000000000000000000000000002",
				"user_id":          userID, "initiating_identity_id": nil,
				"session_generation": int64(0), "purpose": "link", "provider": "google",
				"nonce": "", "pkce_verifier": "", "redirect_after": "/profile/settings",
				"expires_at": baseTime.Add(5 * time.Minute), "consumed_at": nil,
				"verified_source_user_id": nil, "verified_source_sub": "",
				"ticket_expires_at": nil, "committed_at": nil,
				"created_at": baseTime,
			},
		}},
		{Table: "user_merges", Rows: []row{
			{
				"id":                   "e1d20000-0000-0000-0000-000000000001",
				"source_user_id":       "22222222-2222-2222-2222-2222222222m1",
				"target_user_id":       userID,
				"initiated_by_user_id": userID, "initiated_by_identity_id": nil,
				"mode": "admin", "status": "completed",
				"source_email_snapshot": "merged-source@fixture.example",
				"target_email_snapshot": "fixture@fixture.example",
				"preview_hash":          "0000000000000000000000000000000000000000000000000000000000000003",
				"manifest_json":         `{"movedIdentities":1}`,
				"merged_at":             baseTime, "rolled_back_at": nil, "rolled_back_by_user_id": nil,
			},
		}},

		// ---- User terminal workspaces ----
		{Table: "user_terminal_workspaces", Rows: []row{
			{
				"id":                 "c1d00000-0000-0000-0000-000000000001",
				"user_id":            userID,
				"agent_ids":          `["` + agentID + `"]`,
				"frontmost_agent_id": agentID,
				"schema_version":     1,
				"revision":           1,
				"update_time":        baseTime,
			},
		}},

		{Table: "user_exec_containers", Rows: []row{
			{
				"id":         "c1d00000-0000-0000-0000-000000000002",
				"user_id":    userID,
				"agent_id":   agentID,
				"created_at": baseTime,
				"updated_at": baseTime,
			},
		}},

		// ---- Conduit session registry (relay_instances is the FK parent of
		// conduit_sessions; conduit_principal_epochs is standalone) ----
		{Table: "relay_instances", Rows: []row{
			{ // NULL public_endpoint: internal-only relay
				"instance_id": "relay-fixture-1", "generation": baseTime.UnixMilli(),
				"internal_endpoint": "http://relay-fixture-1:9811",
				"started_at":        baseTime, "last_seen": baseTime, "draining": false,
			},
		}},
		{Table: "conduit_sessions", Rows: []row{
			{ // agent session: project + exec_scope set, unicode capabilities JSON
				"session_id":     "cs000000-0000-0000-0000-000000000001",
				"principal_kind": "agent", "principal_id": agentID, "project_id": projectID,
				"relay_instance_id": "relay-fixture-1", "relay_generation": baseTime.UnixMilli(),
				"transport": "ws", "endpoint_incarnation": "inc-fixture-1",
				"exec_scope": "scope-fixture-1", "connection_epoch": 1, "draining": false,
				"capabilities": `{"stream_kinds":["pty"],"rpc":["exec"],"endpoint_incarnation":"inc-fixture-1",` +
					`"exec_scope":"scope-fixture-1","transport_limits":{"max_frame":1048576,"idle_timeout_s":60},` +
					`"incarnation_source":"launch_id","note":"naïve café 北京 😀"}`,
				"connected_at": baseTime, "last_seen": baseTime,
			},
			{ // broker session: NULL project_id and exec_scope, default-ish capabilities
				"session_id":     "cs000000-0000-0000-0000-000000000002",
				"principal_kind": "broker", "principal_id": brokerID, "project_id": nil,
				"relay_instance_id": "relay-fixture-1", "relay_generation": baseTime.UnixMilli(),
				"transport": "ws", "endpoint_incarnation": "binc-fixture-1",
				"exec_scope": nil, "connection_epoch": 1, "draining": true,
				"capabilities": `{}`,
				"connected_at": baseTime, "last_seen": baseTime,
			},
		}},
		{Table: "conduit_principal_epochs", Rows: []row{
			{"id": 1, "principal_kind": "agent", "principal_id": agentID, "epoch": 1},
			{"id": 2, "principal_kind": "broker", "principal_id": brokerID, "epoch": 1},
		}},

		// ---- Hub-instance registry (health dashboard F3; standalone,
		// primary key only) ----
		{Table: "hub_instances", Rows: []row{
			{ // live instance: NULL stopped_at, normalised checks, empty stats
				"instance_id": "scion-hub-0-0b1f6c2e-5d4a-4c3b-9a8f-7e6d5c4b3a21",
				"label":       "scion-hub-0", "version": "v1.2.3",
				"started_at": baseTime, "last_seen": baseTime, "stopped_at": nil,
				"status": "degraded",
				"checks": `{"colocated_broker":"unhealthy","database":"healthy",` +
					`"workspace_storage_mount_verification":"unavailable"}`,
				"stats": `{}`,
			},
			{ // cleanly stopped instance: stopped_at set
				"instance_id": "3c2b1a09-8f7e-4d6c-b5a4-938271605f4e",
				"label":       "hub-host-1", "version": "v1.2.2",
				"started_at": baseTime, "last_seen": baseTime, "stopped_at": baseTime,
				"status": "healthy", "checks": `{"database":"healthy"}`,
				"stats": `{}`,
			},
		}},

		// ---- Chat message retention (hub.chat_retention; policy and
		// per-project counts only, never message IDs or content) ----
		{Table: "chat_retention_runs", Rows: []row{
			{
				"id": "5b0c1e2d-3f4a-4b5c-8d6e-7f8091a2b3c4", "trigger": "sweep", "dry_run": false,
				"started_at": baseTime, "finished_at": baseTime, "status": "ok",
				"actor":  nil,
				"policy": `{"messages_retention_days":30,"main_cutoff":"2025-12-02T12:00:00Z"}`,
				"counts": `{"` + projectID + `":{"main":12,"addressees":12,"mentions":3,"stars":1,"ext":12}}`,
				"error":  nil,
			},
		}},
		{Table: "chat_retention_cursors", Rows: []row{
			{
				"phase": "main", "cursor_created": baseTime, "cursor_id": "6c1d2e3f-4a5b-4c6d-9e7f-8091a2b3c4d5",
				"reset_at": baseTime, "last_applied_cutoff": baseTime, "updated_at": baseTime,
			},
		}},

		// ---- Decision retention (hub.decision_retention; policy and
		// per-project counts only, never decision IDs or content) ----
		{Table: "decision_retention_runs", Rows: []row{
			{
				"id": "7d2e3f4a-5b6c-4d7e-8f90-1a2b3c4d5e6f", "trigger": "sweep", "dry_run": false,
				"started_at": baseTime, "finished_at": baseTime, "status": "ok",
				"actor":  nil,
				"policy": `{"retention_days":90,"cutoff":"2025-10-03T12:00:00Z"}`,
				"counts": `{"` + projectID + `":{"decisions":2,"answers":1}}`,
				"error":  nil,
			},
		}},

		// ---- Secret encryption policy and migrations (ptone/scion#1530
		// §6; key IDs and progress only, never key material) ----
		{Table: "hub_encryption_policy", Rows: []row{
			{ // the singleton row (id is always 1), bound to the migration below
				"id": 1, "generation": int64(2), "min_reader_version": 2,
				"allowed_write_kids": `["fixture-k2"]`, "required_read_kids": `["fixture-k1","fixture-k2"]`,
				"migration_id": "e5000000-0000-4000-8000-000000000001",
				"state":        "rewrapping", "updated_at": baseTime,
			},
		}},
		{Table: "hub_encryption_migrations", Rows: []row{
			{ // running job with plaintext admission
				"id": "e5000000-0000-4000-8000-000000000001", "source_generation": int64(1),
				"target_kid": "fixture-k2", "state": "running",
				"last_scanned_id":         "00000000-0000-4000-8000-000000000042",
				"plaintext_read_admitted": true,
				"scanned":                 int64(42), "rewritten": int64(40), "failures": int64(0),
				"created": baseTime, "updated": baseTime,
			},
			{ // verified job: admission cleared, empty cursor default
				"id": "e5000000-0000-4000-8000-000000000002", "source_generation": int64(0),
				"target_kid": "fixture-k1", "state": "verified",
				"last_scanned_id": "", "plaintext_read_admitted": false,
				"scanned": int64(7), "rewritten": int64(7), "failures": int64(0),
				"created": baseTime, "updated": baseTime,
			},
		}},

		// ---- Test infrastructure marker (admin tier A0, ptone/scion#4240;
		// single row, written only by `scion server test-infra mark`) ----
		{Table: "test_infra_marker", Rows: []row{
			{
				"id": "test-infra-marker", "hub_id": "fixture-test-hub",
				"class": "test", "created_at": baseTime,
				"created_by_host": "fixture-host",
				"attested":        `{"bucket":"fixture-bucket","broker_ids":["fixture-broker"]}`,
				// A fixed placeholder, not a real key: 64 bytes, as the
				// mark command writes.
				"web_session_key": []byte(strings.Repeat("k", 64)),
			},
		}},

		// ---- Test identity web-login codes (WS1, ptone/scion#4240) ----
		{Table: "test_identity_login_codes", Rows: []row{
			{
				"id": "c0de0000-0000-0000-0000-000000000001", "user_id": userID,
				"code_hash":            strings.Repeat("ab", 32),
				"issued_by":            userID,
				"issuer_credential_id": "",
				"expires_at":           baseTime.Add(5 * time.Minute),
				"consumed_at":          nil,
				"created_at":           baseTime,
			},
		}},

		// ---- Workload-bound issuer delegations (test identities phase X2,
		// ptone/scion#4240): one live row (NULL revoked_at/revoked_by) and
		// one revoked row ----
		{Table: "test_identity_delegations", Rows: []row{
			{
				"id": "d1000000-0000-0000-0000-000000000001", "grantor_id": userID,
				"workload_sub": "100000000000000000001", "scope": "test_identity:issue",
				"member_cap": 5, "label": "fixture-window", "created_at": baseTime,
				"expires_at": baseTime.Add(8 * time.Hour), "revoked_at": nil, "revoked_by": nil,
			},
			{
				"id": "d1000000-0000-0000-0000-000000000002", "grantor_id": userID,
				"workload_sub": "100000000000000000001", "scope": "test_identity:issue",
				"member_cap": 2, "label": "", "created_at": baseTime,
				"expires_at": baseTime.Add(time.Hour), "revoked_at": baseTime.Add(time.Minute), "revoked_by": userID,
			},
		}},

		// ---- Forced user deletions (ptone/scion#2143): a tombstone in state
		// stopping (NULL completed_at) and a completed one whose user row is
		// gone; their agents, one per outcome kind that leaves a record ----
		{Table: "user_deletions", Rows: []row{
			{
				"id": "de100000-0000-0000-0000-000000000001", "user_id": "22222222-2222-2222-2222-2222222222d1",
				"state": "stopping", "requested_by_kind": "user", "requested_by_id": userID,
				"credential_kind": "session", "requested_at": baseTime, "completed_at": nil,
				"last_reconciled_at": baseTime.Add(time.Minute),
				"before_summary":     `{"role":"member","status":"active","kind":"human"}`,
				"orphaned_by_revoke": `[{"agentId":"` + agentID + `","edgeId":"ed100000-0000-0000-0000-000000000001"}]`,
				"last_error":         "agent 33333333: runtime broker unavailable",
			},
			{
				"id": "de100000-0000-0000-0000-000000000002", "user_id": "22222222-2222-2222-2222-2222222222d2",
				"state": "completed", "requested_by_kind": "user", "requested_by_id": userID,
				"credential_kind": "session", "requested_at": baseTime, "completed_at": baseTime.Add(10 * time.Minute),
				"last_reconciled_at": nil, "before_summary": "", "orphaned_by_revoke": "[]", "last_error": "",
			},
		}},
		{Table: "user_deletion_agents", Rows: []row{
			{
				"id": "de200000-0000-0000-0000-000000000001", "deletion_id": "de100000-0000-0000-0000-000000000001",
				"agent_id": agentID, "slug": "fixture-agent", "project_id": projectID, "outcome": "failed",
				"attempts": 3, "last_error": "runtime broker unavailable", "updated_at": baseTime.Add(time.Minute),
			},
			{
				"id": "de200000-0000-0000-0000-000000000002", "deletion_id": "de100000-0000-0000-0000-000000000002",
				"agent_id": "33333333-3333-3333-3333-3333333333d2", "slug": "", "project_id": "", "outcome": "removed",
				"attempts": 1, "last_error": "", "updated_at": baseTime.Add(9 * time.Minute),
			},
		}},

		// ---- Durable delivery queue items (pkg/durablequeue, ptone/scion#8025) ----
		{Table: "durable_queue_items", Rows: []row{
			{
				"seq": int64(1), "kind": "fixture.echo", "dedup_key": "dq000000-0000-0000-0000-000000000001",
				"project_id": projectID, "payload": `{"echo":"fixture"}`,
				"not_before": baseTime, "created_at": baseTime,
				"attempts": 1, "permanent_failures": 0,
				"next_attempt_at": baseTime.Add(time.Minute),
				"lease_owner":     "", "lease_until": nil, "last_error": "unavailable: fixture",
			},
		}},

		// ---- System One provider instances (ptone/scion#8044) ----
		{Table: "system_one_instances", Rows: []row{
			{
				"id": "50100000-0000-0000-0000-000000000001", "name": "typesafe-prod",
				"adapter": "typesafe", "model": "", "endpoint": "https://provider.example.com/v1",
				"location": "", "auth_kind": "api_key", "auth_secret_name": "TYPESAFE_API_KEY",
				"auth_header_name": "", "auth_scopes": nil, "auth_audience": "",
				"options":       `{"mode":"strict"}`,
				"max_in_flight": 8, "rate_per_sec": 0.0, "max_input_tokens": 0, "call_timeout_ns": int64(5 * time.Second),
				"allow_private_network": false, "enabled": true, "revision": int64(1),
				"created_by": userID, "updated_by": userID,
				"created_at": baseTime, "updated_at": baseTime,
			},
		}},

		// ---- Triggers & webhook endpoints (ptone/scion#8028) ----
		{Table: "webhook_endpoints", Rows: []row{
			{
				"id": webhookEndpointID, "project_id": projectID,
				"name": "fixture-webhook", "description": "Fixture webhook endpoint",
				"owner_principal_kind": "user", "owner_principal_id": userID, "owner_credential_kind": "session",
				"secret_version": 1, "signature_mode": "scion_v1", "status": "active",
				"created_by": userID, "last_received_at": baseTime,
				"receive_count": 1, "reject_count": 0,
				"created": baseTime, "updated": baseTime,
			},
		}},
		{Table: "triggers", Rows: []row{
			{
				"id": triggerID, "project_id": projectID,
				"name": "fixture-trigger", "description": "Fixture webhook trigger",
				"source_kind": "webhook", "source_id": webhookEndpointID,
				"match_types": `["webhook.received"]`, "match_dialect": "", "match_rule": "",
				"match_rules": `[{"dialect":"cel","expr":"true"}]`,
				"action_type": "message", "action_payload": `{"agentId":"` + agentID + `","agentName":"fixture-agent","message":"hi","wake":true}`,
				"subject_dialect": "cel", "subject_rule": "", "subject_mode": "new",
				"include_agent_messages": false,
				"status":                 "active", "status_reason": "",
				"last_fire_at": baseTime, "last_fire_status": "fired", "last_fire_error": "",
				"fire_count": 1, "error_count": 0,
				"initiator_principal_kind": "user", "initiator_principal_id": userID,
				"initiator_credential_kind": "session", "initiator_credential_id": "",
				"initiator_credential_snapshot": "", "attribution_version": 1, "authorization_revision": 1,
				"authority_ceiling_kind": "principal", "authority_ceiling_version": 0,
				"authority_ceiling_permission_ids": `[]`, "authority_ceiling_boundary_kind": "",
				"authority_ceiling_boundary_project_id": "", "authority_ceiling_source_expires_at": nil,
				"fixture_root_id": "", "fixture_issuer_id": "",
				"created_by": userID, "created": baseTime, "updated": baseTime,
			},
		}},
		{Table: "trigger_events", Rows: []row{
			{
				"id": triggerEventID, "project_id": projectID,
				"source_kind": "webhook", "source_id": webhookEndpointID,
				"type": "webhook.received", "subject": "webhook:" + webhookEndpointID,
				"dedup_key":   "deliv-fixture-001",
				"body_sha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
				"occurred_at": baseTime, "received_at": baseTime,
				"attributes": `{"endpoint_name":"fixture-webhook","event":"received"}`,
				"lists":      `{"labels":["bug"]}`,
				"headers":    `{"content-type":"application/json"}`,
				"payload":    unicodeJSON, "payload_bytes": len(unicodeJSON),
				"facts": "", "origin": "",
				"status": "processed", "match_count": 1, "fire_count": 1,
				"error": "", "processed_at": baseTime.Add(time.Second), "created": baseTime,
			},
		}},
		{Table: "trigger_fires", Rows: []row{
			{
				"id": triggerFireID, "project_id": projectID,
				"trigger_id": triggerID, "event_id": triggerEventID,
				"subject": "webhook:" + webhookEndpointID, "action_type": "message",
				"status": "fired", "error": "", "result_ref": messageID,
				"matched_through": "1/1", "decided_dialect": "cel",
				"rule_trace":    `{"elements":[{"i":1,"dialect":"cel","class":"matched","duration_ms":1}]}`,
				"executor_kind": "trigger", "executor_id": "trigger:" + triggerID,
				"initiator_principal_kind": "user", "initiator_principal_id": userID,
				"initiator_credential_kind": "session", "initiator_credential_id": "",
				"initiator_credential_snapshot": "", "attribution_version": 1, "authorization_revision": 1,
				"lease_until": baseTime.Add(time.Minute), "started_at": baseTime,
				"finished_at": baseTime.Add(time.Second), "created": baseTime,
			},
		}},
		{Table: "trigger_subject_claims", Rows: []row{
			{
				"id": triggerSubjectClaimID, "trigger_id": triggerID,
				"subject": "webhook:" + webhookEndpointID, "state": "active",
				"agent_id": agentID, "event_id": triggerEventID, "fire_id": triggerFireID,
				"claimed_at": baseTime, "bound_at": baseTime.Add(time.Second), "released_at": nil,
			},
		}},
		{Table: "chat_trigger_project_sources", Rows: []row{
			{
				"id": chatTriggerProjectSourceID, "project_id": projectID,
				"group_enabled": true, "direct_enabled": false,
				"updated_by": userID, "updated_at": baseTime,
			},
		}},

		// ---- Message policies and content-free decision records (ptone/scion#8047) ----
		{Table: "message_policies", Rows: []row{
			{
				"id": "b1000000-0000-0000-0000-000000000001", "project_id": projectID,
				"name": "no-prose-choices", "description": "Require structured choice prompt",
				"enabled": true, "mode": "shadow",
				"scope":             `{"surfaces":["agent_to_user","agent_to_conversation"],"sender":{"all_agents":true}}`,
				"system_one_refs":   nil,
				"chain":             `{"v":1,"steps":[{"id":"check","role":"violation","dialect":"cel","expr":"!message.has_choices && message.body.matches(\"(?i)\\\\bchoose\\\\b\")"}],"reject_reason":"Policy {policy} blocked prose choice to {recipient}","reject_remediation":"Resend using scion message --choices."}`,
				"on_uncertain":      "",
				"on_failed":         "admit",
				"on_failed_reasons": `{"cost_limit":"reject"}`,
				"revision":          int64(1),
				"created_by":        userID, "updated_by": userID,
				"created_at": baseTime, "updated_at": baseTime,
			},
		}},
		// ---- Consumer-neutral rule proposals (ptone/scion#10464) ----
		{Table: "rule_proposals", Rows: []row{
			{
				"id":                      "b3000000-0000-0000-0000-000000000001",
				"project_id":              projectID,
				"consumer":                "trigger",
				"target_id":               nil,
				"base_revision":           nil,
				"verb":                    "create",
				"content":                 `{"name":"proposed-trigger","match":{"types":["webhook.received"]}}`,
				"content_digest":          "sha256:8b6cb1bd20f6938f22013d95beb10f5487ac051a8fe7f5ccb87b46483a507c2d",
				"proposer_principal_kind": "agent",
				"proposer_principal_id":   agentID,
				"status":                  "pending",
				"approver_principal_kind": nil,
				"approver_principal_id":   nil,
				"decision_ref":            nil,
				"decided_at":              nil,
				"created_at":              baseTime,
				"updated_at":              baseTime,
				"expires_at":              baseTime.Add(24 * time.Hour),
			},
		}},
		{Table: "message_policy_decisions", Rows: []row{
			{ // rejected before message persistence: message_id is NULL
				"id": "b2000000-0000-0000-0000-000000000001", "project_id": projectID,
				"policy_id":       "b1000000-0000-0000-0000-000000000001",
				"policy_name":     "no-prose-choices",
				"policy_revision": int64(1),
				"mode":            "enforce",
				"surface":         "agent_to_user",
				"sender_kind":     "agent", "sender_id": agentID,
				"recipient_kind": "user", "recipient_id": userID,
				"message_id": nil,
				"class":      "violation", "action": "rejected",
				"reason": "violation_matched", "cel_error_reason": "",
				"evaluation": `{"dialect":"cel","matched":true}`,
				"elapsed_ms": int64(2),
				"created_at": baseTime,
			},
			{ // shadow observation on a persisted message: message_id populated
				"id": "b2000000-0000-0000-0000-000000000002", "project_id": projectID,
				"policy_id":       "b1000000-0000-0000-0000-000000000001",
				"policy_name":     "no-prose-choices",
				"policy_revision": int64(1),
				"mode":            "shadow",
				"surface":         "agent_to_conversation",
				"sender_kind":     "agent", "sender_id": agentID,
				"recipient_kind": "conversation", "recipient_id": conversationID,
				"message_id": messageID,
				"class":      "failed", "action": "shadow",
				"reason": "cel_failed", "cel_error_reason": "cost_limit",
				"evaluation": "",
				"elapsed_ms": int64(5),
				"created_at": baseTime.Add(time.Minute),
			},
		}},

		// ---- Tokenomics Track 1 operational usage ledger (ptone/scion#9233) ----
		{Table: "run_attribution", Rows: []row{
			{ // full row with billing_user_id and labels_at_launch
				"run_id": "run-fixture-0001", "launch_id": "launch-fixture-0001",
				"generation": 1, "prior_run_id": "",
				"hub_id": "hub-fixture-0001", "project_id": projectID,
				"agent_id": agentID, "agent_slug": "agent-alpha",
				"broker_id": brokerID, "billing_user_id": userID,
				"owner_id": userID, "created_by": userID,
				"harness": "claude", "harness_config": "claude",
				"template": "default", "harness_config_digest": "sha256:aaa",
				"template_digest": "sha256:bbb", "harness_build": "2.1.0",
				"labels_at_launch":     `{"issue":"ptone/scion#9233"}`,
				"metering_writer_mode": "hub_sink", "usage_live_source": "native",
				"capture_policy": "off", "notice_version": "",
				"backfill_existing": false, "legal_hold": false,
				"created_at": baseTime,
			},
			{ // principal-less run with NULL billing_user_id and NULL digests
				"run_id": "run-fixture-0002", "launch_id": "",
				"generation": 1, "prior_run_id": "run-fixture-0001",
				"hub_id": "hub-fixture-0001", "project_id": projectID,
				"agent_id": agentID, "agent_slug": "agent-alpha",
				"broker_id": brokerID, "billing_user_id": nil,
				"owner_id": nil, "created_by": nil,
				"harness": "gemini-cli", "harness_config": "gemini-cli",
				"template": "default", "harness_config_digest": nil,
				"template_digest": nil, "harness_build": nil,
				"labels_at_launch": nil, "metering_writer_mode": "",
				"usage_live_source": "", "capture_policy": "",
				"notice_version": "", "backfill_existing": false,
				"legal_hold": false, "created_at": baseTime.Add(time.Minute),
			},
		}},
		{Table: "trajectory_segments", Rows: []row{
			{
				"id":                   "c2000000-0000-0000-0000-000000000001",
				"hub_id":               "hub-fixture-0001",
				"origin_hub_id":        "hub-fixture-0001",
				"project_id":           projectID,
				"agent_id":             agentID,
				"run_id":               "run-fixture-0001",
				"harness":              "claude",
				"native_relative_path": ".claude/projects/-workspace/sess-fixture.jsonl",
				"artifact_kind":        "jsonl_append",
				"generation":           0,
				"byte_start":           int64(0),
				"byte_end":             int64(1024),
				"raw_sha256":           "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				"compressed_size":      int64(256),
				"compressed_sha256":    "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
				"incomplete_tail":      false,
				"session_id":           "sess-fixture",
				"upload_source":        "agent",
				"object_path":          "hub-fixture-0001/trajectories/v1/raw/project=" + projectID + "/agent=" + agentID + "/run=run-fixture-0001/claude/.claude/projects/-workspace/sess-fixture.jsonl/g0-0000000000000000.seg.gz",
				"manifest_path":        "hub-fixture-0001/trajectories/v1/raw/project=" + projectID + "/agent=" + agentID + "/run=run-fixture-0001/claude/.claude/projects/-workspace/sess-fixture.jsonl/g0-0000000000000000.seg.gz.manifest.json",
				"status":               "committed",
				"normalize_status":     "pending",
				"created_at":           baseTime,
				"committed_at":         baseTime.Add(time.Second),
				"prepare_expires_at":   baseTime.Add(15 * time.Minute),
			},
		}},
		{Table: "trajectory_harvests", Rows: []row{
			{
				"id":                   "c3000000-0000-0000-0000-000000000001",
				"harvest_id":           "harv-fixture-0001",
				"hub_id":               "hub-fixture-0001",
				"project_id":           projectID,
				"agent_id":             agentID,
				"broker_id":            brokerID,
				"run_id":               "run-fixture-0001",
				"trigger":              "post_exit",
				"outcome":              "complete",
				"trajectory":           "shipped",
				"usage":                "drained",
				"segments_committed":   1,
				"bytes_committed":      int64(256),
				"pending_bytes":        int64(0),
				"oldest_pending_at":    nil,
				"usage_events_drained": 1,
				"usage_events_pending": 0,
				"error_code":           "",
				"error":                "",
				"started_at":           baseTime,
				"finished_at":          baseTime.Add(time.Second),
				"created_at":           baseTime.Add(time.Second),
			},
		}},
		{Table: "upload_sessions", Rows: []row{
			{
				"id":               "upl_fixture000000000000000000000001",
				"hub_id":           "hub-fixture-0001",
				"owner_kind":       "user",
				"owner_id":         userID,
				"target_kind":      "workspace",
				"scope_project_id": projectID,
				"dest_path":        "data/model.bin",
				"overwrite":        true,
				"file_name":        "model.bin",
				"media_type":       "application/octet-stream",
				"declared_size":    int64(1048576),
				"received":         int64(0),
				"staging_ref":      ".scion-upload-upl_fixture000000000000000000000001.partial",
				"state":            "uploading",
				"takeovers":        0,
				"idle_expires_at":  baseTime.Add(time.Hour),
				"hard_expires_at":  baseTime.Add(24 * time.Hour),
				"created_at":       baseTime,
				"updated_at":       baseTime,
			},
		}},
		{Table: "usage_events", Rows: []row{
			{ // measured tokens with cache_write_1h and reported cost
				"id":     "c1000000-0000-0000-0000-000000000001",
				"hub_id": "hub-fixture-0001", "event_id": "evt-fixture-0001",
				"run_id": "run-fixture-0001", "project_id": projectID,
				"agent_id": agentID, "billing_user_id": userID,
				"broker_id": brokerID, "harness": "claude",
				"model": "claude-sonnet-4-6", "model_source": "event",
				"usage_source": "native", "source_kind": "otlp_log",
				"source_identity": "request_id", "native_request_id": "req-001",
				"session_id_hash": "hash-001", "status": "success",
				"calls": int64(1), "input": int64(100), "output": int64(50),
				"cache_read": int64(25), "cache_write": int64(10),
				"cache_write_1h": int64(4), "reasoning": int64(12),
				"token_status": "reported", "malformed_fields": `[]`,
				"reported_cost_micros": int64(1500), "reported_cost_currency": "USD",
				"reported_cost_source": "claude",
				"event_ts":             baseTime, "received_at": baseTime.Add(time.Second),
				"producer_epoch": "epoch-1", "producer_seq": int64(1),
				"anomalous": false, "charged_group_ids": `[]`,
				"quota_weight_revision": int64(1), "quota_group_ids": `[]`,
				"relocated_from_hub_id": nil,
			},
			{ // unknown tokens stored as SQL NULL (three-state nullability)
				"id":     "c1000000-0000-0000-0000-000000000002",
				"hub_id": "hub-fixture-0001", "event_id": "evt-fixture-0002",
				"run_id": "run-fixture-0002", "project_id": projectID,
				"agent_id": agentID, "billing_user_id": nil,
				"broker_id": brokerID, "harness": "gemini-cli",
				"model": "gemini-2.5-pro", "model_source": "configured",
				"usage_source": "hooks", "source_kind": "hook",
				"source_identity": "none", "native_request_id": nil,
				"session_id_hash": nil, "status": "success",
				"calls": int64(1), "input": nil, "output": nil,
				"cache_read": nil, "cache_write": nil,
				"cache_write_1h": nil, "reasoning": nil,
				"token_status": "not_reported", "malformed_fields": nil,
				"reported_cost_micros": nil, "reported_cost_currency": nil,
				"reported_cost_source": nil,
				"event_ts":             baseTime.Add(time.Minute), "received_at": baseTime.Add(time.Minute + time.Second),
				"producer_epoch": "epoch-2", "producer_seq": int64(1),
				"anomalous": false, "charged_group_ids": nil,
				"quota_weight_revision": nil, "quota_group_ids": nil,
				"relocated_from_hub_id": nil,
			},
		}},
		{Table: "usage_rollups_daily", Rows: []row{
			{
				"id":           "c2000000-0000-0000-0000-000000000001",
				"bucket_start": time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
				"project_id":   projectID, "billing_user_id": userID,
				"agent_id": agentID, "harness": "claude",
				"model": "claude-sonnet-4-6", "usage_source": "native",
				"calls": int64(1), "error_calls": int64(0),
				"input": int64(100), "output": int64(50),
				"cache_read": int64(25), "cache_write": int64(10),
				"cache_write_1h": int64(4), "reasoning": int64(12),
				"reported_cost_micros": int64(1500), "events": int64(1),
				"null_token_events":  int64(0),
				"input_known_events": int64(1), "output_known_events": int64(1),
				"cache_read_known_events": int64(1), "cache_write_known_events": int64(1),
				"cache_write_1h_known_events": int64(1), "reasoning_known_events": int64(1),
				"presence_tracked_events": int64(1),
				"first_event_ts":          baseTime, "last_event_ts": baseTime,
			},
		}},
		{Table: "usage_rollups_hourly", Rows: []row{
			{
				"id":           "c2100000-0000-0000-0000-000000000001",
				"bucket_start": time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC),
				"project_id":   projectID, "billing_user_id": userID,
				"agent_id": agentID, "harness": "claude",
				"model": "claude-sonnet-4-6", "usage_source": "native",
				"calls": int64(1), "error_calls": int64(0),
				"input": int64(100), "output": int64(50),
				"cache_read": int64(25), "cache_write": int64(10),
				"cache_write_1h": int64(4), "reasoning": int64(12),
				"reported_cost_micros": int64(1500), "events": int64(1),
				"null_token_events":  int64(0),
				"input_known_events": int64(1), "output_known_events": int64(1),
				"cache_read_known_events": int64(1), "cache_write_known_events": int64(1),
				"cache_write_1h_known_events": int64(1), "reasoning_known_events": int64(1),
				"presence_tracked_events": int64(1),
				"first_event_ts":          baseTime, "last_event_ts": baseTime,
			},
		}},
		{Table: "usage_scope_counters_daily", Rows: []row{
			{
				"id":         "c3000000-0000-0000-0000-000000000001",
				"scope_kind": "project", "scope_id": projectID,
				"day_utc":         time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
				"tokens_summable": int64(185), "calls": int64(1), "unmeasured_calls": int64(0),
			},
		}},
		{Table: "usage_group_rollups_daily", Rows: []row{
			{
				"id":               "c6000000-0000-0000-0000-000000000001",
				"day_utc":          time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
				"group_id":         groupID,
				"project_scope_id": "",
				"origin":           "ingest",
				"tokens_summable":  int64(185),
				"input":            int64(100),
				"output":           int64(50),
				"cache_read":       int64(25),
				"cache_write":      int64(10),
				"calls":            int64(1),
				"events":           int64(1),
			},
		}},
		{Table: "usage_group_member_rollups_daily", Rows: []row{
			{
				"id":               "c6100000-0000-0000-0000-000000000001",
				"day_utc":          time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
				"group_id":         groupID,
				"project_scope_id": "",
				"billing_user_id":  userID,
				"origin":           "ingest",
				"tokens_summable":  int64(185),
				"calls":            int64(1),
				"events":           int64(1),
			},
		}},
		{Table: "usage_group_budget_seeds", Rows: []row{
			{
				"id":                  "c7000000-0000-0000-0000-000000000001",
				"group_id":            groupID,
				"activated_at":        baseTime,
				"seed_from_utc":       time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
				"cutoff_at":           baseTime.Add(2 * time.Minute),
				"ended_at":            nil,
				"frozen_member_ids":   `["` + userID + `"]`,
				"member_snapshot_set": true,
				"finalized":           true,
				"state_version":       int64(2),
				"created_at":          baseTime,
				"updated_at":          baseTime,
			},
		}},
		{Table: "usage_budget_state", Rows: []row{
			{
				"id":                  "c5000000-0000-0000-0000-000000000001",
				"limit_definition_id": limitDefID,
				"scope_kind":          "project",
				"scope_id":            projectID,
				"project_scope_id":    "",
				"window_start_utc":    time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
				"window_end_utc":      time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC),
				"state":               "ok",
				"consumed_at_eval":    int64(185),
				"cap_at_eval":         int64(100000),
				"thresholds_notified": int64(0),
				"state_version":       int64(1),
				"created_at":          baseTime,
				"updated_at":          baseTime,
			},
		}},
		{Table: "meter_health", Rows: []row{
			{
				"id":       "c4000000-0000-0000-0000-000000000001",
				"agent_id": agentID, "run_id": "run-fixture-0001",
				"producer_epoch": "epoch-1", "last_receipt_at": baseTime,
				"last_contiguous_seq": int64(1), "max_seq_seen": int64(1),
				"missing_ranges": nil, "last_source_activity_at": baseTime,
				"supported_signals": `["agent.usage","telemetry.health"]`,
				"anomalous_count":   int64(0), "schema_drift_detected": false,
				"final_state": "open", "updated_at": baseTime,
			},
		}},
		{Table: "pricing_overrides", Rows: []row{
			{
				"id":                            "c6000000-0000-0000-0000-000000000001",
				"model_key":                     "claude-sonnet-4-6",
				"provider":                      "anthropic",
				"service_tier":                  "default",
				"context_tier_threshold_tokens": int64(0),
				"effective_from":                baseTime,
				"effective_to":                  nil,
				"input_per_1m":                  "2.5",
				"output_per_1m":                 "12.5",
				"cache_read_per_1m":             nil,
				"cache_write_5m_per_1m":         nil,
				"cache_write_1h_per_1m":         nil,
				"speed_multiplier":              nil,
				"priority":                      100,
				"pricing_source":                "operator_override",
				"notes":                         "fixture override",
				"created_by":                    userID,
				"created_at":                    baseTime,
				"updated_at":                    baseTime,
			},
		}},
		{Table: "pricing_aliases", Rows: []row{
			{
				"id":         "c7000000-0000-0000-0000-000000000001",
				"alias":      "fixture-sonnet-alias",
				"model_key":  "claude-sonnet-4-6",
				"notes":      "fixture alias",
				"created_by": userID,
				"created_at": baseTime,
				"updated_at": baseTime,
			},
		}},
		{Table: "pricing_config_revisions", Rows: []row{
			{
				"id":         "default",
				"revision":   int64(1),
				"updated_at": baseTime,
			},
		}},
		{Table: "quota_weight_revisions", Rows: []row{
			{
				"revision":                  int64(1),
				"effective_from":            baseTime,
				"input_weight_millis":       int64(1000),
				"output_weight_millis":      int64(5000),
				"cache_read_weight_millis":  int64(50),
				"cache_write_weight_millis": int64(1250),
				"created_by":                userID,
			},
		}},
		{Table: "quota_weight_head", Rows: []row{
			{
				"id":               int64(1),
				"current_revision": int64(1),
				"updated_at":       baseTime,
			},
		}},
		{Table: "quota_usage_daily", Rows: []row{
			{
				"id":                          "cf000000-0000-0000-0000-000000000001",
				"scope_kind":                  "user",
				"scope_id":                    userID,
				"project_scope_id":            "",
				"day_utc":                     time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
				"weight_revision":             int64(1),
				"input_tokens":                int64(100),
				"output_tokens":               int64(20),
				"cache_read_tokens":           int64(800),
				"cache_write_tokens":          int64(80),
				"input_weighted_millis":       int64(100000),
				"output_weighted_millis":      int64(100000),
				"cache_read_weighted_millis":  int64(40000),
				"cache_write_weighted_millis": int64(100000),
				"event_count":                 int64(1),
				"input_known_events":          int64(1),
				"output_known_events":         int64(1),
				"cache_read_known_events":     int64(1),
				"cache_write_known_events":    int64(1),
				"excluded_anomalies":          int64(0),
				"unmetered_calls":             int64(0),
				"saturated":                   false,
				"last_receipt_at":             baseTime.Add(time.Second),
			},
		}},
		{Table: "quota_agent_origins", Rows: []row{
			{
				"child_agent_id":    agentID,
				"parent_agent_id":   "cf000000-0000-0000-0000-000000000002",
				"parent_run_id":     "run-fixture-parent-1",
				"inherited_user_id": userID,
				"created_at":        baseTime,
			},
		}},
		{Table: "quota_pool_observations", Rows: []row{
			{
				"id":               "cf000000-0000-0000-0000-000000000003",
				"group_id":         groupID,
				"project_scope_id": "",
				"window_kind":      "week",
				"started_at":       baseTime,
				"ended_at":         nil,
				"had_gap":          false,
				"updated_at":       baseTime,
			},
		}},
		{Table: "quota_interventions", Rows: []row{
			{
				"id":             "cf000000-0000-0000-0000-000000000004",
				"agent_id":       agentID,
				"run_id":         "run-fixture-1",
				"generation":     1,
				"revision":       int64(2),
				"action":         "stop_and_pause",
				"status":         "pending",
				"due_at":         baseTime.Add(30 * time.Second),
				"lease_owner":    "",
				"lease_until":    nil,
				"attempt_count":  0,
				"rule_refs":      `[{"limit_def_id":"00000000-0000-0000-0000-000000000001","limit_name":"llm_units_per_project_week","scope_kind":"project","scope_id":"` + projectID + `","window_start_utc":"2026-01-01T00:00:00Z","action":"stop_and_pause","crossing_id":"fixture-crossing-1"}]`,
				"noticed_action": "stop_and_pause",
				"notice_sent_at": baseTime,
				"reason":         "",
				"last_error":     "",
				"terminal_at":    nil,
				"created_at":     baseTime,
				"updated_at":     baseTime,
			},
		}},
		{Table: "personal_delegates", Rows: []row{
			{
				"id":            "c8000000-0000-0000-0000-000000000001",
				"owner_user_id": userID,
				"kind":          "live_agent",
				"display_name":  "Live Agent",
				"created_at":    baseTime,
				"updated_at":    baseTime,
			},
		}},
		{Table: "delegate_pending_replies", Rows: []row{
			{
				"id":                "c9000000-0000-0000-0000-000000000001",
				"delegate_id":       "c8000000-0000-0000-0000-000000000001",
				"owner_user_id":     userID,
				"conversation_id":   conversationID,
				"message_id":        "ca000000-0000-0000-0000-000000000001",
				"sender_agent_id":   agentID,
				"sender_agent_slug": "fixture-agent",
				"project_id":        projectID,
				"state":             "pending",
				"created_at":        baseTime,
			},
		}},
		{Table: "voice_continuations", Rows: []row{
			{
				"id":                      "cb000000-0000-0000-0000-000000000001",
				"owner_user_id":           userID,
				"continuation_token":      "vc_fixture_continuation_token_000000000001",
				"transport_epoch":         int64(1),
				"owner_hub_instance":      "hub-fixture-1",
				"active_device_id":        "vd_fixture_device_1",
				"focused_conversation_id": conversationID,
				"focused_project_id":      projectID,
				"revision":                int64(1),
				"created_at":              baseTime,
				"updated_at":              baseTime,
				"expires_at":              baseTime.Add(24 * time.Hour),
			},
		}},
		{Table: "voice_send_intents", Rows: []row{
			{
				"id":                    "cc000000-0000-0000-0000-000000000001",
				"owner_user_id":         userID,
				"continuation_id":       "cb000000-0000-0000-0000-000000000001",
				"request_id":            "drf_0123456789abcdef0123456789abcdef",
				"utterance_id":          "utt_fixture_1",
				"stage":                 "accepted",
				"owner_generation":      int64(1),
				"revision":              int64(2),
				"target_agent_id":       agentID,
				"target_agent_slug":     "fixture-agent",
				"target_project_id":     projectID,
				"target_project_slug":   "fixture-project",
				"message_id":            messageID,
				"outcome_reason":        "",
				"created_at":            baseTime,
				"updated_at":            baseTime,
				"reconcile_deadline_at": baseTime.Add(30 * time.Second),
				"settled_at":            baseTime,
			},
		}},
		{Table: "voice_playback_leases", Rows: []row{
			{
				"owner_user_id":   userID,
				"device_id":       "vd_fixture_device_1",
				"continuation_id": "cb000000-0000-0000-0000-000000000001",
				"hub_instance_id": "hub-fixture-1",
				"generation":      int64(1),
				"acquired_at":     baseTime,
				"renewed_at":      baseTime,
				"expires_at":      baseTime.Add(15 * time.Second),
				"expires_at_ms":   baseTime.Add(15 * time.Second).UnixMilli(),
			},
		}},
		{Table: "voice_playback_attempts", Rows: []row{
			{
				"id":               "cd000000-0000-0000-0000-000000000001",
				"owner_user_id":    userID,
				"item_kind":        "reply",
				"item_id":          "c9000000-0000-0000-0000-000000000001",
				"reply_id":         "c9000000-0000-0000-0000-000000000001",
				"message_id":       "ca000000-0000-0000-0000-000000000001",
				"lease_generation": int64(1),
				"device_id":        "vd_fixture_device_1",
				"state":            "completed",
				"started_at":       baseTime,
				"ended_at":         baseTime,
			},
		}},
		{Table: "voice_proactive_preferences", Rows: []row{
			{
				"owner_user_id":       userID,
				"enabled":             true,
				"delivery_mode":       "cards_only",
				"allowed_project_ids": `["` + projectID + `"]`,
				"project_scope":       "selected",
				"allowed_agent_ids":   `[]`,
				"agent_scope":         "all_in_projects",
				"muted_agent_ids":     `[]`,
				"allowed_categories":  `["blocker","completion","decision"]`,
				"quiet_hours_enabled": false,
				"quiet_start_minute":  nil,
				"quiet_end_minute":    nil,
				"quiet_timezone":      "UTC",
				"revision":            int64(1),
				"updated_at":          baseTime,
			},
		}},
		{Table: "voice_device_permissions", Rows: []row{
			{
				"id":                  "ce000000-0000-0000-0000-000000000001",
				"owner_user_id":       userID,
				"installation_id":     "vi_fixture_device_01",
				"device_label":        "Fixture Browser",
				"allow_announcements": false,
				"muted":               false,
				"revision":            int64(1),
				"last_seen_at":        baseTime,
				"updated_at":          baseTime,
			},
		}},
		{Table: "voice_proactive_updates", Rows: []row{
			{
				"id":                     "cf000000-0000-0000-0000-000000000001",
				"owner_user_id":          userID,
				"source_key":             "message:ca000000-0000-0000-0000-000000000001",
				"source_message_id":      "ca000000-0000-0000-0000-000000000001",
				"source_conversation_id": conversationID,
				"project_id":             projectID,
				"sender_agent_id":        agentID,
				"sender_agent_slug":      "fixture-agent",
				"project_slug":           "fixture-project",
				"category":               "completion",
				"topic":                  "fixture-build",
				"topic_revision":         int64(1),
				"topic_state":            "open",
				"summary":                "Fixture build completed.",
				"decision_id":            nil,
				"idempotency_key":        nil,
				"delivery_status":        "card_only",
				"seen_at":                nil,
				"snooze_until":           nil,
				"snooze_next_session":    false,
				"dismissed_at":           nil,
				"acted_on_at":            nil,
				"claimed_lease_gen":      int64(0),
				"attempt_state":          "none",
				"recap_state":            "none",
				"recap_claim_id":         nil,
				"recap_attempt_id":       nil,
				"recap_lease_gen":        int64(0),
				"recap_claimed_at":       nil,
				"recap_settled_at":       nil,
				"recap_outcome":          "",
				"cursor_seq":             int64(1),
				"revision":               int64(1),
				"created_at":             baseTime,
				"updated_at":             baseTime,
				"expires_at":             baseTime.Add(24 * time.Hour),
			},
		}},
		{Table: "voice_proactive_rate_events", Rows: []row{
			{
				"id":               "d0000000-0000-0000-0000-000000000001",
				"owner_user_id":    userID,
				"kind":             "single_update",
				"update_id":        "cf000000-0000-0000-0000-000000000001",
				"lease_generation": int64(1),
				"claimed_at_ms":    baseTime.UnixMilli(),
			},
		}},
		{Table: "voice_memory_states", Rows: []row{
			{
				"id":             "d1000000-0000-0000-0000-000000000001",
				"owner_user_id":  userID,
				"memory_version": 1,
				"paused":         false,
				"updated_at":     baseTime,
			},
		}},
		{Table: "voice_memory_entries", Rows: []row{
			{
				"id":               "d2000000-0000-0000-0000-000000000001",
				"owner_user_id":    userID,
				"project_id":       projectID,
				"scope_key":        projectID,
				"kind":             "alias",
				"normalized_key":   "release team",
				"display_text":     "By release team I mean Atlas",
				"normalized_value": "Atlas",
				"ref_kind":         "none",
				"source_kind":      "web_manual",
				"pinned":           true,
				"revision":         1,
				"created_at":       baseTime,
				"updated_at":       baseTime,
			},
		}},
		{Table: "user_presence_leases", Rows: []row{
			{
				"id":                 "d3000000-0000-0000-0000-000000000001",
				"user_id":            userID,
				"client_id":          "fixture-browser-1",
				"state":              "active",
				"session_generation": int64(1),
				"updated_at":         baseTime,
				"expires_at":         baseTime.Add(150 * time.Second),
			},
		}},
		{Table: "user_presence_states", Rows: []row{
			{
				"user_id":            userID,
				"state":              "active",
				"state_changed_at":   baseTime,
				"debounced_online":   false,
				"pending_offline_at": nil,
				"edge_seq":           int64(0),
				"updated_at":         baseTime,
			},
		}},
	}
}
