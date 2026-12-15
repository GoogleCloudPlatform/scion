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
	"hash/fnv"
)

// The interfaces in this file are OPTIONAL capabilities that a store backend may
// implement to support running N stateless hub processes against one shared
// database (the multi-replica Postgres deployment, D3).
//
// They are deliberately kept out of the core store.Store interface so that:
//   - backends that do not need cluster coordination (e.g. the single-writer
//     SQLite store, or test fakes that embed store.Store) are unaffected;
//   - callers degrade gracefully via a type assertion: when the capability is
//     absent the caller falls back to the historical single-process behavior,
//     which is correct for a single replica.
//
// See /scion-volumes/scratchpad/postgres-integration/CONCURRENCY-AUDIT.md for
// the per-site mapping of which primitive guards which read-modify-write path.

// AdvisoryLockKey identifies a piece of cluster-wide-once work. Keys must be
// stable across releases and unique per logical job, because they are passed to
// pg_try_advisory_lock as the lock identifier. The chosen values are arbitrary
// but fixed; the 0x5C10 ("SCIO") prefix namespaces them away from any advisory
// keys a future feature might pick. Pick a non-contiguous or domain-hashed
// value in an unused gap rather than the next sequential hex key so parallel
// PRs do not collide on rebase.
type AdvisoryLockKey int64

const (
	// LockScheduleEvaluator guards the recurring schedule-evaluator tick so a
	// single replica claims and fires due schedules per tick.
	LockScheduleEvaluator AdvisoryLockKey = 0x5C100001
	// LockAgentHeartbeatTimeout guards the stale-agent → offline sweep.
	LockAgentHeartbeatTimeout AdvisoryLockKey = 0x5C100002
	// LockAgentStalledDetection guards the stalled-agent sweep.
	LockAgentStalledDetection AdvisoryLockKey = 0x5C100003
	// LockSoftDeletePurge guards the soft-deleted-agent / old-event purge.
	LockSoftDeletePurge AdvisoryLockKey = 0x5C100004
	// LockGitHubAppHealthCheck guards the periodic GitHub App installation
	// health check.
	LockGitHubAppHealthCheck AdvisoryLockKey = 0x5C100005
	// LockBrokerAffinityReap guards the stale broker-affinity + stuck dispatch reaper.
	LockBrokerAffinityReap AdvisoryLockKey = 0x5C100006
	// LockBrokerHeartbeatTimeout guards the stale-broker → offline sweep.
	LockBrokerHeartbeatTimeout AdvisoryLockKey = 0x5C100015
	// LockBrokerMessageSweep guards the periodic stuck-pending-message sweep (B5-2).
	LockBrokerMessageSweep AdvisoryLockKey = 0x5C100007
	// LockSchemaMigration guards startup schema migration and built-in seed data
	// so concurrent Hub replicas do not race while applying Ent migrations.
	LockSchemaMigration AdvisoryLockKey = 0x5C100008
	// LockGitHubResolutionCacheEviction guards the periodic GitHub skill resolution
	// cache eviction (purges expired entries).
	LockGitHubResolutionCacheEviction AdvisoryLockKey = 0x5C10000A
	// LockDiscordGateway serializes the Discord Gateway WebSocket connection
	// across standalone Discord bot replicas. Only the lock holder opens the
	// Gateway; standby instances retry periodically and promote on acquisition.
	LockDiscordGateway AdvisoryLockKey = 0x5C100009

	// LockTelegramWebhook serializes the Telegram setWebhook registration
	// call so only one standalone instance registers the webhook URL at a time.
	LockTelegramWebhook AdvisoryLockKey = 0x5C10000D

	// LockA2ABridgeSweep guards the Hub scheduler's recurring A2A bridge
	// sweep job. The Hub (not the bridge) holds this lock to POST
	// /internal/sweep to the bridge's external URL at most once per tick.
	LockA2ABridgeSweep AdvisoryLockKey = 0x5C10000E

	// LockHubSettingsSeed guards first-boot seeding of operational settings
	// from settings.yaml into the hub_settings table (settings-db §3.9).
	// Only the replica that acquires this lock performs the seed; others skip.
	LockHubSettingsSeed AdvisoryLockKey = 0x5C10000B

	// LockExposedPortsSweep guards the periodic exposed-ports cleanup sweep
	// that removes stale port registrations for agents that are no longer
	// running (stopped, deleted, etc.).
	LockExposedPortsSweep AdvisoryLockKey = 0x5C10000C

	// LockStorageMigration guards MigrateStorageOnFirstBoot so only one
	// replica copies legacy un-namespaced GCS objects to the hub-scoped
	// prefix at boot time.
	LockStorageMigration AdvisoryLockKey = 0x5C10000F

	// LockBundledResources guards BootstrapBundledResources so only one
	// replica seeds embedded templates/harness-configs/skills into DB+GCS
	// at boot time.
	LockBundledResources AdvisoryLockKey = 0x5C100010

	// LockRecoveryAuthz guards the offline authorization recovery command
	// (scion server recover-authz). It prevents concurrent recovery
	// operations and ensures no server is running during recovery.
	LockRecoveryAuthz AdvisoryLockKey = 0x5C100020

	// LockReincarnationSweep guards the periodic replica-safe sweep that
	// fails stale non-terminal `scion reincarnate` records and agent
	// reincarnation_state left behind by a replica that crashed or
	// restarted mid-migration (design §3.7).
	LockReincarnationSweep AdvisoryLockKey = 0x5C100022

	// LockStartClaimReaper guards the periodic start-claim reaper, which
	// demotes start claims whose lease expired and releases unconfirmed
	// claims once the runtime shows the start's outcome.
	LockStartClaimReaper AdvisoryLockKey = 0x5C100024

	// LockMembershipStandingSweep guards the periodic full membership
	// standing sweep that asks the hub to re-evaluate users whose project
	// access may have ended.
	LockMembershipStandingSweep AdvisoryLockKey = 0x5C100026

	// LockMembershipExpiryScan guards the periodic scan for expired project
	// role bindings. It is separate from LockMembershipStandingSweep so the
	// two tasks, which can fire on the same tick, never skip each other.
	LockMembershipExpiryScan AdvisoryLockKey = 0x5C100027

	// LockMembershipStopRetry guards the periodic retry of container stops
	// for held agents, so one replica sends them per tick.
	LockMembershipStopRetry AdvisoryLockKey = 0x5C100028

	// LockPluginSecretsMigration guards the one-shot migration of plugin
	// secrets from settings/config files to the secret backend at boot time.
	// The numeric value 0x5C100011 is a persisted advisory-lock key shared
	// across replicas and must not change; renaming the Go identifier is safe,
	// but changing the value would break mutual exclusion across mixed-version
	// replicas.
	LockPluginSecretsMigration AdvisoryLockKey = 0x5C100011

	// LockNonceCacheEviction guards the periodic HMAC nonce cache eviction
	// that purges expired nonce entries from the database.
	LockNonceCacheEviction AdvisoryLockKey = 0x5C100012

	// LockChatLinkCodeEviction guards the periodic chat link code cleanup
	// that deletes expired entries from the chat_link_codes table.
	LockChatLinkCodeEviction AdvisoryLockKey = 0x5C100013

	// LockWebchatMigration guards webchat store data migrations so only
	// one replica runs them during multi-replica cold start.
	LockWebchatMigration AdvisoryLockKey = 0x5C100014

	// LockDataMigrations guards boot-time conversation-model data
	// migrations (DM key re-key, message backfill) so that concurrent
	// replicas do not duplicate work. On SQLite the lock is a no-op
	// (single-writer), so the guarded code must also be conflict-safe
	// on its own merits.
	//
	// Originally allocated 0x5C100014 on the Tranche G branch. Main
	// independently allocated that same value to LockWebchatMigration and
	// shipped first, so the key was renumbered. Then 0x5C100015 collided
	// with upstream's LockBrokerHeartbeatTimeout, so the key was
	// renumbered again to 0x5C100016. Advisory locks are ephemeral
	// session locks — never persisted, and a no-op on SQLite — so
	// renumbering is safe.
	LockDataMigrations AdvisoryLockKey = 0x5C100016

	// LockNotificationDispatchSweep guards the periodic undispatched-notification
	// re-delivery sweep so only one replica per tick scans and retries agent
	// notifications that were not dispatched (e.g. subscriber had no broker).
	// Originally allocated 0x5C10000D but that collided with LockTelegramWebhook
	// after upstream added it; renumbered to 0x5C100017.
	LockNotificationDispatchSweep AdvisoryLockKey = 0x5C100017

	// LockReleaseUpdateCheck guards the scheduled release update check so only
	// one replica per tick checks for a new binary release (binary-tier
	// deployments). See design doc §6 "Scheduled Update Check".
	LockReleaseUpdateCheck AdvisoryLockKey = 0x5C100018

	// LockFailedMessageRetention guards the periodic purge of messages in
	// dispatch_state="failed" that have exceeded the configured retention
	// window (messaging.failed_message_retention_days).
	LockFailedMessageRetention AdvisoryLockKey = 0x5C100019

	// LockAgentLaunchDeadline guards RunLaunchReaperTick, the T1 async-create
	// launch reaper (design t1-async-create-v11.md §3.7). Unlike every other
	// key in this block it is NOT taken through the AdvisoryLocker interface:
	// the reaper needs a transaction-scoped pg_try_advisory_xact_lock (so the
	// lock and every statement of the tick share one connection and are
	// released together at commit/rollback), which AdvisoryLocker's
	// session-level, dedicated-connection TryAdvisoryLock cannot express. The
	// constant is registered here only so the numeric key is allocated
	// centrally and cannot collide with another lock; RunLaunchReaperTick
	// issues `SELECT pg_try_advisory_xact_lock($1)` against it directly on its
	// own hand-built *sql.Tx.
	LockAgentLaunchDeadline AdvisoryLockKey = 0x5C10001A

	// Retired per-object class ID values. They are reserved and must not be
	// reused for another lock:
	//   - 0x5C101001: per-project workspace provisioning (NFS first access).
	//     Workspace provisioning serializes with a file lock on the shared
	//     filesystem instead (see pkg/provision).
	//   - 0x5C101003: per-agent start of an agent whose home is on NFS. Starts
	//     are serialized by the hub start claim instead.
	//
	// Per-object class IDs are intentionally in a different range
	// (0x5C10_1xxx) from the singleton keys (0x5C10_0xxx) to avoid
	// collisions when the two-int lock form's classid is compared against
	// the single-int form's key — Postgres treats them as separate
	// namespaces, but keeping them visually distinct aids debugging.

	// LockQuotaEnforcement is the CLASS ID for per-scope quota enforcement
	// locks. It is used with the two-int advisory lock form
	// pg_try_advisory_lock(classid, objid), where classid is this constant
	// and objid is StableProjectHash(scopeID). This serializes concurrent
	// quota checks for the same scope so that the "check count + reserve"
	// sequence is atomic, preventing over-allocation.
	LockQuotaEnforcement AdvisoryLockKey = 0x5C101002

	// LockNeverSuspendQuota is the CLASS ID for per-project row-only
	// max_never_suspend_agents_per_project quota enforcement locks
	// (pg_try_advisory_lock(classid, StableProjectHash(projectID))). Keeping it
	// distinct from LockQuotaEnforcement prevents never-suspend creates, PATCHes,
	// and restores from contending with concurrent max_agents_per_project
	// Reserve calls in the same project on Postgres.
	LockNeverSuspendQuota AdvisoryLockKey = 0x5C10100A

	// LockBrokerQuotaReconcile guards the periodic (and startup, tick 0)
	// reconcile of stale max_agents_per_broker reservations (ptone/scion#1963)
	// — rows left with released_at IS NULL for agents that are no longer in a
	// counted phase (stopped/suspended/error) or no longer exist.
	LockBrokerQuotaReconcile AdvisoryLockKey = 0x5C100021

	// LockConduitRegistryReap guards the conduit registry maintenance
	// singleton (design v2.4 §3.4): ReapStaleRelays, ReapStaleSessions and
	// PruneRelayInstances run together under this one lock, as the registry
	// requires.
	LockConduitRegistryReap AdvisoryLockKey = 0x5C100023

	// LockBrokerJoinTokenCleanup guards the periodic removal of expired
	// broker join tokens.
	LockBrokerJoinTokenCleanup AdvisoryLockKey = 0x5C100025

	// LockTelegramSchema serializes the Telegram plugin's Postgres schema
	// creation so replicas starting together against one database do not
	// run the CREATE IF NOT EXISTS statements concurrently.
	LockTelegramSchema AdvisoryLockKey = 0x5C100029

	// LockNotificationOrphanGC guards the periodic removal of acknowledged
	// notifications whose agent and subscription are both gone.
	LockNotificationOrphanGC AdvisoryLockKey = 0x5C10002A

	// LockHubInstancePrune guards the hourly hub-instance registry prune
	// (health dashboard F3 design §5.11), so one replica per tick deletes
	// hub_instances rows past the 24 h retention.
	LockHubInstancePrune AdvisoryLockKey = 0x5C10002B
	// LockTestIdentityIssuance serializes test identity issuance
	// (UserStore.LockTestFixtureIssuance) so the per-issuer and hub-wide
	// live-identity caps are checked and applied atomically. Like
	// LockAgentLaunchDeadline it is a transaction-scoped
	// pg_advisory_xact_lock, not taken through AdvisoryLocker.
	LockTestIdentityIssuance AdvisoryLockKey = 0x5C10002C
	// LockTestIdentityReaper guards the periodic test identity expiry
	// reaper (ptone/scion#4240, Phase 3b), so one replica per tick holds
	// expired identities' agents and purges what each one created.
	LockTestIdentityReaper AdvisoryLockKey = 0x5C10002D

	// LockChatRetention guards the chat message retention sweeper
	// ("chat-retention"), so one replica per tick walks and purges messages
	// older than the hub-wide retention window. The sweep cursor lives in the
	// database, so a failover resumes where the last holder stopped.
	LockChatRetention AdvisoryLockKey = 0x5C10002E

	// LockInvitedHubRoleGuard serializes the invited-user hub-role guard
	// (GroupStore.LockInvitedHubRoleGuard, ptone/scion#8081) across
	// concurrent transactions that bind a built-in system hub role to a
	// group or add an invited user or child group to a group, preventing
	// READ COMMITTED write skew on PostgreSQL. Allocated as the next
	// singleton key in the 0x5C10_0xxx block after LockChatRetention
	// (0x5C10002E), and acquired first in transaction lock order via
	// transaction-scoped pg_advisory_xact_lock (not AdvisoryLocker).
	LockInvitedHubRoleGuard AdvisoryLockKey = 0x5C10002F

	// LockAgentDelegatedCredentialPurge guards the hourly purge of agent
	// delegated credential rows that expired more than the retention
	// period ago (.design/agent-delegation.md §18.1). A value in an unused
	// gap of the range, so it does not collide with a key added next to
	// the highest one.
	LockAgentDelegatedCredentialPurge AdvisoryLockKey = 0x5C10001E

	// LockHubSettingsGuardedBatch serializes guarded hub settings batches
	// (HubSettingGuardedBatchWriter): a transaction-scoped
	// pg_advisory_xact_lock taken before the batch reads and locks its
	// rows, so a read guard on a section with no row (which FOR UPDATE
	// cannot lock) still holds against a concurrent batch. A value in an
	// unused gap of the range.
	LockHubSettingsGuardedBatch AdvisoryLockKey = 0x5C10001F

	// LockPendingSecretExpiry guards the periodic pending secret expiry
	// sweep ("pending-secret-expiry"), so one replica per tick deletes
	// expired pending secrets and releases their held values. A value in an
	// unused gap of the range.
	LockPendingSecretExpiry AdvisoryLockKey = 0x5C10001B

	// LockSecretRequestExpiry guards the periodic secret-request expiry and
	// stale-claim recovery sweep ("secret-request-expiry", ptone/scion#8747).
	LockSecretRequestExpiry AdvisoryLockKey = 0x5C100033

	// LockScheduledExecRunSweep guards the scheduled exec run sweeper
	// ("scheduled-exec-run-sweep", ptone/scion#7883), so one replica per tick
	// polls the outcomes of unfinished exec runs no live tracker owns and
	// records runs past their lease as abandoned. A value in an unused gap of
	// the range.
	LockScheduledExecRunSweep AdvisoryLockKey = 0x5C10001C

	// LockScheduledExecPollClaim serializes ClaimScheduledExecRunsForPoll's
	// per-agent turn sequence allocation (ptone/scion#8096) via a
	// transaction-scoped pg_advisory_xact_lock on PostgreSQL, not taken
	// through AdvisoryLocker.
	LockScheduledExecPollClaim AdvisoryLockKey = 0x5C10001D

	// LockAgentIdleSuspend guards the periodic idle auto-suspend sweep
	// ("agent-idle-suspend", ptone/scion#7947), so one replica per tick
	// scans and enqueues eligible idle/completed/harness_error agents.
	LockAgentIdleSuspend AdvisoryLockKey = 0x5C100030

	// LockNFSOrphanScan guards the daily NFS agent-directory orphan scan
	// ("nfs-orphan-scan", ptone/scion#7932), so one replica per tick scans
	// the shared project storage and records kind=nfs_tree runtime_orphans.
	LockNFSOrphanScan AdvisoryLockKey = 0x5C100031

	// LockAuditRecordCleanup guards the hourly periodic cleanup of mutation
	// audit records older than server.hub.audit_retention_days
	// ("audit-record-cleanup", ptone/scion#2232).
	LockAuditRecordCleanup AdvisoryLockKey = 0x5C100032

	// LockReleaseAutoUpdate guards the periodic daily release auto-update
	// scheduler singleton ("release-auto-update") so only one replica per
	// tick evaluates the daily window and writes system.auto_update_state.
	LockReleaseAutoUpdate AdvisoryLockKey = 0x5C100034

	// LockCommandRunSweep guards the periodic command-run lease-expiry sweeper
	// ("command-run-sweep", ptone/scion#9278), so one replica per tick
	// resolves expired queued/waking/dispatching/running command runs.
	LockCommandRunSweep AdvisoryLockKey = 0x5C100035

	// LockDecisionRetention guards the settled-decision retention sweeper
	// ("decision-retention", ptone/scion#8984), so one replica per tick
	// walks and purges settled decision prompts older than the configured
	// retention window.
	LockDecisionRetention AdvisoryLockKey = 0x5C100036

	// LockUsageRetention guards the Track 1 usage-ledger bounded retention
	// sweeper ("usage-retention", ptone/scion#9237), so at most one replica
	// runs batched retention deletes across usage_events, rollups, scope
	// counters, meter_health, and run_attribution at a time.
	LockUsageRetention AdvisoryLockKey = 0x5C100037

	// LockUploadQuota serializes CreateUploadSession quota checks and inserts
	// (ptone/scion#8654 §3.8) via a transaction-scoped pg_advisory_xact_lock
	// on PostgreSQL, not taken through AdvisoryLocker.
	LockUploadQuota AdvisoryLockKey = 0x5C100038

	// LockUploadSessionSweep guards the periodic upload-session expiry and
	// staging-cleanup sweeper ("upload-session-sweep", ptone/scion#8654 §3.7),
	// so at most one replica sweeps expired/terminal upload sessions per tick.
	LockUploadSessionSweep AdvisoryLockKey = 0x5C100039

	// LockUsageGroupSeedReconcile guards the nightly pooled-group budget seed
	// reconciliation job ("usage-group-seed-reconcile", ptone/scion#9243),
	// ensuring at most one replica scans for missing/incomplete seeds at a time.
	LockUsageGroupSeedReconcile AdvisoryLockKey = 0x5C10003A

	// LockDeletionHoldRetry guards the 1-minute deletion custody-hold retry
	// singleton ("deletion-hold-retry", ptone/scion#9254), ensuring at most
	// one replica re-dispatches held agent deletes per tick.
	LockDeletionHoldRetry AdvisoryLockKey = 0x5C10003B

	// LockAnalyticsExport guards the periodic Hub-to-object-storage analytics
	// export singleton ("analytics-export", ptone/scion#9262), ensuring at most
	// one replica exports batches and advances export cursors per tick.
	LockAnalyticsExport AdvisoryLockKey = 0x5C10003C

	// LockCloudLoggingUsageForwarder guards the periodic Cloud Logging
	// agent.usage forwarder singleton ("cloud-logging-usage-forwarder",
	// ptone/scion#9262), ensuring at most one replica forwards committed
	// usage_events and advances the forwarder cursor per tick.
	LockCloudLoggingUsageForwarder AdvisoryLockKey = 0x5C10003D

	// LockRuleProposalExpiry guards the periodic rule-proposal expiry sweeper
	// ("rule-proposal-expiry", ptone/scion#10465), ensuring at most one replica
	// per tick transitions overdue pending proposals to expired.
	LockRuleProposalExpiry AdvisoryLockKey = 0x5C10003E

	// LockPricingConfig serializes Hub pricing override and alias mutations
	// (PricingConfigStore.LockPricingConfig, ptone/scion#9266) across replicas
	// via a transaction-scoped pg_advisory_xact_lock on PostgreSQL so full-set
	// resolver validation and writes never race under READ COMMITTED.
	LockPricingConfig AdvisoryLockKey = 0x5C10003F

	// LockTrajectoryManifestRepair guards the periodic trajectory segment
	// manifest repair sweeper ("trajectory-manifest-repair", ptone/scion#10808),
	// ensuring at most one replica per tick repairs missing manifests and
	// reconciles legacy pending rows.
	LockTrajectoryManifestRepair AdvisoryLockKey = 0x5C100040

	// LockSCIMTokenIssuance serializes SCIM bearer token issuance inside WithTx
	// (GoogleCloudPlatform/scion#6159) via a transaction-scoped
	// pg_advisory_xact_lock on PostgreSQL so the active-token cap check and
	// insert are atomic across replicas.
	LockSCIMTokenIssuance AdvisoryLockKey = 0x5C100041

	// LockChatSearchTrigramIndex serializes the startup background build of
	// the PostgreSQL pg_trgm GIN index on messages.msg (ptone/scion#7587) so
	// concurrent Hub replicas do not race to run CREATE INDEX CONCURRENTLY.
	LockChatSearchTrigramIndex AdvisoryLockKey = 0x5C100042

	// LockMaintenanceClaimReaper guards the periodic maintenance claim liveness
	// reaper ("maintenance-claim-reaper", ptone/scion#10827), ensuring at most
	// one replica per tick aborts running maintenance operations and runs whose
	// claiming hub instance is no longer live.
	LockMaintenanceClaimReaper AdvisoryLockKey = 0x5C100043

	// LockAgentCredentialPurge guards the hourly purge of expired
	// agent_credentials rows past the post-expiry retention grace window
	// (ptone/scion#12281), ensuring at most one replica purges batches per tick.
	LockAgentCredentialPurge AdvisoryLockKey = 0x5C100044

	// LockCLIReleaseMirror guards the periodic CLI release mirror singleton
	// ("cli-release-mirror", ptone/scion#12743) so only one replica per tick
	// mirrors the running Hub release's CLI archives into shared storage.
	LockCLIReleaseMirror AdvisoryLockKey = 0x5C100045

	// LockCLIReleaseWrite serializes CLI release storage writes and catalog
	// CAS commits across Hub replicas (upload, mirror commit, delete, and
	// retention GC) so concurrent writers cannot interleave blob/SHA256SUMS
	// updates or overwrite admin-uploaded releases.
	LockCLIReleaseWrite AdvisoryLockKey = 0x5C100046

	// LockLowVolumeRetention guards the hourly retention sweeper for
	// low-volume event/history tables (command_runs, command_requests,
	// artifact_event, broker_dispatch; ptone/scion#12279).
	LockLowVolumeRetention AdvisoryLockKey = 0x5C100051

	// LockTableRetentionSweep guards the periodic Hub DB table retention
	// sweeper ("table-retention-sweep", ptone/scion#12276), ensuring at most
	// one replica per tick purges expired inactive SA assignments, released
	// usage reservations, converted session metrics, and terminal leaf
	// delegation edges.
	LockTableRetentionSweep AdvisoryLockKey = 0x5C100052

	// LockTrajectoryRetention guards the periodic trajectory segment and
	// harvest retention sweeper ("trajectory-retention", ptone/scion#12275),
	// ensuring at most one replica per tick purges old confirmed rows.
	LockTrajectoryRetention AdvisoryLockKey = 0x5C100053

	// LockUserPresenceSweep guards the periodic Scion-wide user presence
	// lease-expiry sweep (ptone/scion#12774) via transaction-scoped
	// pg_try_advisory_xact_lock so at most one Hub replica sweeps per tick.
	LockUserPresenceSweep AdvisoryLockKey = 0x5C100054

	// LockAgentEODShutoff guards the periodic end-of-day automatic agent
	// shut-off singleton ("agent-eod-shutoff", GoogleCloudPlatform/scion#4789),
	// ensuring at most one replica evaluates the daily fire window and stops
	// eligible running agents per local calendar day.
	LockAgentEODShutoff AdvisoryLockKey = 0x5C100055

	// LockJiraHealthCheck guards the periodic Jira Cloud health sweep (Phase A4)
	// and serializes site-change / disconnect operational-settings writes
	// against the sweep (ptone/scion#10054, §3.3).
	// Deliberately sits at the top of the singleton range so it does not collide with sequentially allocated keys.
	LockJiraHealthCheck AdvisoryLockKey = 0x5C1000FF

	// LockPendingSecretOwnerWrite is the CLASS ID for the per-owner pending
	// secret write lock: a transaction-scoped
	// pg_advisory_xact_lock(classid, objid) with objid
	// StableProjectHash(owner scope ID), taken by
	// CreateOrReplacePendingSecret so the per-agent and per-owner caps are
	// checked and applied atomically. Like LockQuotaEnforcement it is in the
	// per-object range; it is not taken through AdvisoryLocker.
	LockPendingSecretOwnerWrite AdvisoryLockKey = 0x5C101004

	// LockScheduledEventQuota is the CLASS ID for the per-project scheduled
	// event quota lock: a transaction-scoped pg_advisory_xact_lock(classid,
	// objid) with objid StableProjectHash(project ID), taken by
	// CreateScheduledEventChecked so the exec schedule quotas
	// (ptone/scion#7883) are checked and applied atomically across
	// replicas. In the per-object range; not taken through AdvisoryLocker.
	LockScheduledEventQuota AdvisoryLockKey = 0x5C101005

	// LockScheduledExecOverlap is the CLASS ID for the per-schedule recurring
	// exec overlap lease check (ptone/scion#7884): a transaction-scoped
	// pg_advisory_xact_lock(classid, objid) with objid
	// StableProjectHash(schedule ID), taken by CreateScheduledExecRun so two
	// replicas cannot insert concurrent active-lease runs for one schedule.
	LockScheduledExecOverlap AdvisoryLockKey = 0x5C101006

	// LockTriggerQuota is the CLASS ID for the per-project trigger and
	// webhook-endpoint quota lock: a transaction-scoped
	// pg_advisory_xact_lock(classid, objid) with objid
	// StableProjectHash(project ID), taken inside WithTx via
	// LockTriggerQuota before counting and inserting/updating webhook
	// endpoints and triggers so the per-project and per-source active caps
	// (ptone/scion#8028) hold across concurrent writers on PostgreSQL.
	// In the per-object range; not taken through AdvisoryLocker.
	LockTriggerQuota AdvisoryLockKey = 0x5C101007

	// LockTriggerSubjectOverlap is the CLASS ID for per-(trigger, subject)
	// subject_mode="skip" live-fire overlap serialization (ptone/scion#8031):
	// a transaction-scoped pg_advisory_xact_lock(classid, objid) with objid
	// StableProjectHash(triggerID + "\x00" + subject), taken by
	// ClaimTriggerFireSubjectSkip so concurrent drainers neither double-fire
	// nor mutually skip one subject. In the per-object range; not taken
	// through AdvisoryLocker.
	LockTriggerSubjectOverlap AdvisoryLockKey = 0x5C101008

	// LockTriggerOfflineQueue is the CLASS ID for per-project offline message
	// queue cap serialization (Stage 2 §6.2, ptone/scion#8059): a
	// transaction-scoped pg_advisory_xact_lock(classid, objid) with objid
	// StableProjectHash(projectID), taken by ParkTriggerFireWaiting so
	// concurrent drainers cannot exceed the per-target (100) or per-project
	// (1000) waiting-fire caps. In the per-object range; not taken through
	// AdvisoryLocker.
	LockTriggerOfflineQueue AdvisoryLockKey = 0x5C101009

	// LockCommandRequestQuota is the CLASS ID for per-agent pending command-request
	// cap serialization (ptone/scion#9285, design §4.5): a transaction-scoped
	// pg_advisory_xact_lock(classid, objid) with objid StableProjectHash(agentID),
	// taken by CreateCommandRequestPrompt before counting and inserting so
	// concurrent sends with distinct keys cannot bypass the 10-pending cap on
	// PostgreSQL under READ COMMITTED. In the per-object range; not taken through
	// AdvisoryLocker.
	LockCommandRequestQuota AdvisoryLockKey = 0x5C10100B

	// LockUsageGroupEpisode is the CLASS ID for per-group pooled-budget
	// charging-episode serialization (Tokenomics P3.3, ptone/scion#9243, D6a):
	// a transaction-scoped pg_advisory_xact_lock(classid, objid) with objid
	// StableProjectHash(groupID), taken by OpenUsageGroupChargingEpisode,
	// CloseUsageGroupChargingEpisodeIfInactive, and
	// ExecuteUsageGroupEpisodeSeedPass. In the per-object range; not taken
	// through AdvisoryLocker.
	LockUsageGroupEpisode AdvisoryLockKey = 0x5C10100C

	// LockJiraASAMutation is the CLASS ID for per-ASA credential and row
	// mutation serialization (ptone/scion#10054, Phase A2): taken through
	// AdvisoryLocker.TryAdvisoryLockObject(ctx, LockJiraASAMutation,
	// StableProjectHash(asaID)) by PUT and DELETE handlers across Hub replicas
	// so secret writes/deletes and row OCC checks/deletes cannot interleave.
	LockJiraASAMutation AdvisoryLockKey = 0x5C10100D

	// LockTrajectoryGeneration is the CLASS ID for per-generation snapshot/export
	// metadata consistency serialization (ptone/scion#10613): a transaction-scoped
	// pg_advisory_xact_lock(classid, objid) with objid derived from
	// (agent_id, run_id, harness, native_relative_path, generation), taken by
	// PrepareTrajectorySegment so concurrent prepares for the same generation
	// cannot record inconsistent artifact_size, artifact_sha256, or
	// snapshot_method under PostgreSQL READ COMMITTED. In the per-object range;
	// not taken through AdvisoryLocker.
	LockTrajectoryGeneration AdvisoryLockKey = 0x5C10100E

	// LockSecretMutation is the CLASS ID for per-secret Secret Manager and DB
	// mutation serialization (ptone/scion#11107): taken through
	// AdvisoryLocker.TryAdvisoryLockObject(ctx, LockSecretMutation,
	// StableProjectHash(smName)) by GCPBackend.Set, GCPBackend.Delete, and
	// MigrateLocalToGCP across Hub replicas so external Secret Manager writes
	// and DB row updates/deletes for the same secret cannot interleave.
	LockSecretMutation AdvisoryLockKey = 0x5C10100F

	// LockUserPresenceUser is the CLASS ID for per-user presence lease/state
	// mutation serialization (ptone/scion#12774): a transaction-scoped
	// pg_advisory_xact_lock(classid, objid) with objid StableProjectHash(userID),
	// taken by PresenceStore write operations so the 16-lease cap and effective
	// state recomputation are atomic under concurrent requests on PostgreSQL.
	LockUserPresenceUser AdvisoryLockKey = 0x5C101010

	// LockBrokerBudget is the CLASS ID for per-broker shared CPU/memory
	// budget admission (ptone/scion#12807): a transaction-scoped
	// pg_advisory_xact_lock(classid, objid) with objid
	// StableProjectHash(brokerID), taken by QuotaStore.LockBrokerBudget
	// inside the one admission transaction so the read of active charges
	// and the insert of the new reservation set are atomic across Hub
	// replicas on PostgreSQL. Distinct from LockQuotaEnforcement, whose
	// session-level lock the count-only Reserve path holds for the same
	// broker scope.
	LockBrokerBudget AdvisoryLockKey = 0x5C101011
)

// AdvisoryLocker is implemented by backends that can take a cluster-wide
// advisory lock. It is the singleton/leader primitive for "run this work on
// exactly one replica per tick" jobs (schedule tick, maintenance, cleanup).
//
// On Postgres this is backed by session-level pg_try_advisory_lock held on a
// dedicated connection for the lifetime of the returned release func. On
// single-writer backends (SQLite) the lock is a no-op that always succeeds:
// there is only ever one writer, so the work is already effectively singleton.
type AdvisoryLocker interface {
	// TryAdvisoryLock attempts to acquire the named advisory lock without
	// blocking. If acquired is true the caller owns the lock and MUST call the
	// returned release func exactly once when the critical section ends
	// (release is always non-nil and safe to call even when acquired is false).
	// If acquired is false another replica currently holds the lock and the
	// caller should skip the work this round.
	TryAdvisoryLock(ctx context.Context, key AdvisoryLockKey) (acquired bool, release func() error, err error)

	// TryAdvisoryLockObject acquires a per-object advisory lock using
	// Postgres's two-integer form: pg_try_advisory_lock(classid, objid).
	// classid identifies the lock family (e.g. LockQuotaEnforcement) and
	// objid identifies the specific object within that family (e.g. a
	// stable hash of the scope ID). Two different objIDs under the same
	// classid are independent locks; the same (classid, objid) pair
	// provides mutual exclusion across all replicas.
	//
	// For example, quota enforcement uses it so that two checks for the
	// same scope on different replicas contend on the same
	// (classid, hash(scopeID)) lock; checks for different scopes never
	// contend.
	//
	// On SQLite the lock is a no-op that always succeeds — the single-
	// writer model already serializes the guarded work.
	TryAdvisoryLockObject(ctx context.Context, classID AdvisoryLockKey, objID int32) (acquired bool, release func() error, err error)
}

// StableProjectHash returns a deterministic, cross-node-stable int32 hash
// of a project ID string, suitable for use as the objID argument to
// TryAdvisoryLockObject. It uses FNV-32a, which is fast, deterministic,
// and has good distribution for UUID strings.
//
// The result is cast to int32 (Postgres int4 range) — FNV-32a produces a
// uint32 which wraps into the negative int32 range, but that is fine:
// pg_try_advisory_lock(int4, int4) accepts any int4 value.
func StableProjectHash(projectID string) int32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(projectID)) // hash.Hash.Write never errors
	return int32(h.Sum32())
}

// NOTE: the SERIALIZABLE + retry-on-serialization-failure primitive (P3-4) is
// provided as a concrete, dialect-aware helper on the Ent-backed store
// (entadapter.CompositeStore.RunSerializable) rather than as a store-level
// interface here, because its callback operates on a *sql.Tx and is intended
// for backend-internal multi-row-invariant paths. No core store path requires
// it today (the hot RMW paths use single-row state_version CAS or SELECT ...
// FOR UPDATE, and cross-row uniqueness is enforced by DB constraints); it is
// kept available and tested for future multi-row invariants. See
// CONCURRENCY-AUDIT.md §"Serializable retry".

// ScheduledEventClaimer is implemented by backends that can atomically claim a
// one-shot scheduled event for execution. It is the multi-replica dedup
// primitive for the scheduler's in-memory timers: several replicas may each
// recover the same pending event from the database on startup, but only the
// replica whose atomic UPDATE ... WHERE status = 'pending' affects a row may
// execute the event's side effect (deliver a message, dispatch an agent).
type ScheduledEventClaimer interface {
	// ClaimScheduledEvent atomically transitions a scheduled event from
	// "pending" to claimedStatus. It returns claimed=true if this caller won
	// the claim (the conditional UPDATE affected exactly one row), and
	// claimed=false if the event was already claimed by another replica, was
	// cancelled, or no longer exists. claimedStatus is normally
	// ScheduledEventFired or ScheduledEventExpired.
	ClaimScheduledEvent(ctx context.Context, id string, claimedStatus string) (claimed bool, err error)
}
