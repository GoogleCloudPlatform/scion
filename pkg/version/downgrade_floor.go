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

package version

// DowngradeFloor is the oldest release this binary lets the hub install.
// The running binary refuses older targets (below_downgrade_floor), so the
// check works without older binaries knowing about it.
//
// Bump it, in the same PR, to the first release that contains any schema
// change an older binary cannot ignore: a dropped table or column (see the
// drop block in pkg/ent/entc/client.go AutoMigrate), a new NOT NULL column
// without a default, a narrowed enum, or rewritten values. Releases older
// than the floor would run on a schema they do not understand.
//
// The value must be a nightly-YYYYMMDD release tag. A nightly tag carries its
// midnight UTC date, which update.BelowFloor uses to order cross-channel
// targets (preview and stable releases) by their publish date; a non-nightly
// floor has no embedded date, so cross-channel comparisons return unknown and
// fail closed.
//
// Set it to the first nightly that will contain the migration (nightlies cut
// at ~03:00 UTC) and never later than the earliest preview or stable release
// that contains it. Setting the floor a day late causes that nightly and any
// preview or stable release published on the same day to sort below the floor
// and be refused as downgrade targets (below_downgrade_floor).
//
// Earlier guarded migrations (nightly-20261126):
//   - scheduled_exec_runs makes event_id nullable and adds fire_id plus the
//     scheduled_exec_runs_single_owner CHECK constraint (Stage 2 P8,
//     ptone/scion#8241); pre-P8 binaries fail AutoMigrate on Postgres once any
//     trigger-owned run row exists (SQLSTATE 23502 on SET NOT NULL) and on
//     SQLite table rebuild (SQLITE_CONSTRAINT_NOTNULL 1299).
//   - Retiring the "variable" secret type and introducing "on_demand"
//     (ptone/scion#9160): existing variable rows are rewritten to internal or
//     on_demand or deleted, and the secret_type enums are narrowed; older
//     binaries use a denylist delivery path that would fetch and send on_demand
//     values to brokers, reject on_demand in validators, and return the stored
//     target in runtime-read responses.
//   - agents.message_mode rewrites retired values ("lineage" -> "owner",
//     "branch" -> "direct") and adds "tree" (ptone/scion#9158); older binaries
//     reject the new enum values in Ent MessageModeValidator and deny unknown
//     modes in message authorization.
//
// Earlier guarded migrations (nightly-20261128):
//   - Ordered actions[] per trigger (Stage 2 P9, ptone/scion#9065): loosens
//     trigger_fires uniqueness from (event_id, trigger_id) to
//     (event_id, trigger_id, action_index) and trigger_subject_claims
//     uniqueness from (trigger_id, subject) to (trigger_id, action_index, subject),
//     dropping the legacy unique indexes in AutoMigrate; older binaries
//     re-tighten those unique indexes on AutoMigrate (failing once multi-action
//     rows exist) and cannot read triggers stored in triggers.actions with empty
//     legacy action_type.
//
// Earlier guarded migrations (nightly-20261129):
//   - Agent review requests write bounded principal review grants marked with
//     created_by_ref = "system:review_request" (BoundedReviewCreator,
//     ptone/scion#5548, ptone/scion#9296 Phase 4); older binaries do not
//     recognize that marker in isRoleGated / readGrantFilter / ResolveLink and
//     would treat bounded review grants as ordinary review grants that confer
//     read access without a home-project role.
//   - Ordered rule chains on project message policies (SP1 P1, message_policies.chain
//     nullable JSON column + message_policy_decisions.chain provenance): chain-native
//     policy rows store a fail-closed sentinel in violation_rule so older binaries
//     cannot silently bypass them, and cannot honor the chain column.
//
// Earlier guarded migrations (nightly-20261201):
//   - Widened message-policy chain authoring (W, SP1 §4): chain-native CEL
//     policies may now target all four enforced surfaces (agent_to_user,
//     agent_to_conversation, agent_dm, mention_delivery) in both enforce and
//     shadow modes. A P1-era binary (nightly-20261129) treats widened chains on
//     agent_dm/mention_delivery/shadow as failed/chain_unsupported through
//     on_failed*, so a supported downgrade would stop enforcing widened enforce
//     chains configured with on_failed=admit.
//   - Judgment steps and declarative verdict_mapping on project message-policy
//     chains (SP1/SP2 P4+P5): P1–P3/W binaries evaluate judgment-step chains as
//     failed/chain_unsupported through on_failed (which admits when on_failed=admit)
//     and cannot honor stored system_one or verdict_mapping step fields.
//
// Earlier guarded migrations (nightly-20261202):
//   - Removal of the max-2 judgment steps per policy limit (F6): message-policy
//     chains may now contain up to max_steps (8) judgment steps. A P4+P5-era
//     binary (nightly-20261201) evaluates chains with 3+ judgment steps as
//     failed/chain_unsupported through on_failed (which admits when
//     on_failed=admit), creating a supported-downgrade bypass.
//
// Earlier guarded migrations (nightly-20261204):
//   - Legacy message-policy column removal (R-D): message_policies drops the
//     retired violation_rule, system_one_rule, reject_reason, and
//     reject_remediation columns, tightens chain to NOT NULL, deletes any
//     remaining legacy NULL-chain rows (with content-free mutation_audits),
//     and strips the retired on_failed_reasons["chain_disabled"] key. Older
//     binaries expect those columns and fail to read/write message_policies.
//   - Stops writing messages.thread_id on CreateMessage, PromoteDM, and removes
//     UpdateThreadID / migrateThreadIDs (ptone/scion#9635, P5e of #9001): new
//     message rows store NULL/empty thread_id and rely on conversation_id; older
//     binaries read messages.thread_id for native history, stars, search, and
//     SSE DM privacy and cannot read rows created after P5e.
//
// Earlier guarded migrations (nightly-20261205):
//   - Destructive drop of messages.thread_id and its three indexes
//     (message_thread_id_channel_created_id, message_thread_id_created_id,
//     idx_messages_thread_id) via dropMessagesLegacyColumns in AutoMigrate
//     (ptone/scion#9002, P6 of epic #8959). Pre-P6 binaries still define
//     thread_id on the Ent Message schema and select/query messages.thread_id
//     in Ent and raw SQL, failing once the column is physically dropped.
//
// Earlier guarded migrations (nightly-20261207):
//   - Runtime Broker layout migration (pkg/brokerlayout/apply_unix.go,
//     ptone/scion#11151, ptone/scion#11165, decision D1) writes
//     <globalDir>/broker-workspaces/<slug>, backs up the retired regular-file
//     <globalDir>/projects/<slug>/.scion marker to
//     <globalDir>/project-configs/<slug>__<id8>/.scion/retired-workspace-marker,
//     and removes the retired marker file. Pre-649de09b binaries (including
//     8e6056db) have zero ResolveBrokerWorkspaceConfigDir calls and resolve
//     hub-managed projects solely via regular-file .scion markers, so
//     binary-only downgrade without manual marker reversal breaks resolution.
//
// Earlier guarded migrations (nightly-20261214):
//   - Notification channel secrets moved out of hub_settings["notifications"]
//     into the Hub secret store (ptone/scion#387): hub_settings["notifications"]
//     now persists stripped channel params plus DB-only secret_versions metadata
//     referencing Hub-scoped internal secrets (notif_channel__<id>__<param>).
//     Older binaries read hub_settings["notifications"] directly without
//     resolving secret_versions and fail Validate() on every migrated channel.
//
// Earlier guarded migrations (nightly-20261221):
//   - Destructive drop of chat_trigger_bindings via dropChatTriggerBindingsTable
//     in AutoMigrate, replaced by project-level chat_trigger_project_sources
//     (ptone/scion#12066 Phase 3 Rev 4). Older binaries define ChatTriggerBinding
//     and query chat_trigger_bindings, so downgrading below this floor would
//     recreate an empty bindings table and break chat trigger source resolution.
//
// Earlier guarded migrations (nightly-20261222):
//   - Destructive drop of legacy agent_session_metrics.tokens_input,
//     tokens_output, tokens_cached, and tokens_reasoning columns via
//     dropAgentSessionMetricsLegacyColumns in AutoMigrate (Tokenomics P10.2,
//     ptone/scion#9270). Older binaries define those fields on the Ent
//     AgentSessionMetrics schema and select/sum them in Ent queries, failing
//     once the columns are physically dropped.
//
// Current floor (nightly-20261226):
//   - Duplicate-user merge engine (ptone/scion#12661, PR 3) is the first
//     release that writes users.status = 'merged'. Older binaries' Ent User
//     enum scan fails on an unknown status enum value once any merge commits.
const DowngradeFloor = "nightly-20261226"
