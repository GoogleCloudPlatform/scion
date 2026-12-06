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

package entadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/maintenanceoperation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/maintenanceoperationrun"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// MaintenanceStore implements store.MaintenanceStore using the Ent ORM.
type MaintenanceStore struct {
	client *ent.Client
}

// NewMaintenanceStore creates a new Ent-backed MaintenanceStore.
func NewMaintenanceStore(client *ent.Client) *MaintenanceStore {
	return &MaintenanceStore{client: client}
}

// abortResult is the result message stamped on operations/runs that were
// interrupted by a server restart. Kept identical to the SQLite backend.
const abortResult = `{"error":"` + abortText + `"}`

// abortText is the error text of an operation or run interrupted by a
// server restart.
const abortText = "aborted: server was restarted while operation was running"

// abortTextJSON is abortText as a JSON string.
var abortTextJSON, _ = json.Marshal(abortText)

// SecretHubIDMigrationKey is the maintenance migration key of the
// migration of secrets stored in the Hub database into GCP Secret Manager.
const SecretHubIDMigrationKey = "secret-hub-id-migration"

// SecretHubIDMigrationPreDecodeDescription is the description the
// secret-hub-id-migration row was seeded with before the migration decoded
// and verified values (ptone/scion#6989). A row that still carries it was
// seeded by a release whose migration copied stored forms without
// decoding them; reopenPreDecodeSecretMigration uses it as the one-time
// marker.
const SecretHubIDMigrationPreDecodeDescription = `Migrates hub-scoped secrets from the legacy fixed "hub" scope ID to the per-instance hub ID. Required when upgrading a hub that was created before the hub ID namespacing feature. Only needed for GCP Secret Manager backend.`

// IsPreDecodeSecretMigration reports whether op is a secret-hub-id-migration
// row still carrying the pre-decode description marker (ptone/scion#6989).
// Such a row was seeded by a release whose migration copied stored forms
// without decoding them and must not be treated as a completed decoding
// migration until SeedMaintenanceOperations reopens it and the migration
// completes again.
func IsPreDecodeSecretMigration(op *store.MaintenanceOperation) bool {
	return op != nil && op.Key == SecretHubIDMigrationKey && op.Description == SecretHubIDMigrationPreDecodeDescription
}

// AppliedConfigTZCleanupKey is the maintenance operation key of the
// applied-config TZ cleanup.
const AppliedConfigTZCleanupKey = "applied-config-tz-cleanup"

// AutoExposeEnvNormalizeKey is the maintenance operation key of the
// auto-expose env normalization.
const AutoExposeEnvNormalizeKey = "auto-expose-env-normalize"

// TemplateBlobGCKey is the maintenance operation key of the template blob
// garbage collection (ptone/scion#4221).
const TemplateBlobGCKey = "template-blob-gc"

// PassthroughTranslationReviewKey is the maintenance operation key of the
// sandbox passthrough translation review.
const PassthroughTranslationReviewKey = "passthrough-translation-review"

// GroupParticipantModeCleanupKey is the maintenance operation key of the
// one-time cleanup of legacy group conversation participant rows
// (ptone/scion#5520).
const GroupParticipantModeCleanupKey = "group-participant-mode-cleanup"

// ProjectStorageMigrateKey is the maintenance operation key of the one-shot
// project storage migration.
const ProjectStorageMigrateKey = "project-storage-migrate"

// ChatStarReconcileKey is the maintenance operation key of the starred
// messages reconciliation.
const ChatStarReconcileKey = "chat-star-reconcile"

// ChatRetentionPreviewKey is the maintenance operation key of the chat
// retention preview (a dry run of the chat retention sweep).
const ChatRetentionPreviewKey = "chat-retention-preview"

// ChatRetentionRunKey is the maintenance operation key of a manual chat
// retention sweep.
const ChatRetentionRunKey = "chat-retention-run"

// DecisionRetentionPreviewKey is the maintenance operation key of the
// settled-decision retention preview (dry run with per-project counts).
const DecisionRetentionPreviewKey = "decision-retention-preview"

// DecisionRetentionRunKey is the maintenance operation key of a manual
// settled-decision retention sweep.
const DecisionRetentionRunKey = "decision-retention-run"

// NFSOrphanScanKey is the maintenance operation key of an on-demand
// report-only scan for orphaned agent directories on NFS project storage
// (ptone/scion#7932).
const NFSOrphanScanKey = "nfs-orphan-scan"

// defaultSeedOperations are the built-in maintenance operations and migrations.
// In the SQLite backend these were seeded by migration SQL that minted ids via
// hex(randomblob(...)); here they are seeded in Go with ids generated by the
// Ent schema default (uuid.New) — see SeedMaintenanceOperations.
var defaultSeedOperations = []store.MaintenanceOperation{
	{
		Key:         SecretHubIDMigrationKey,
		Title:       "Migrate Local Secrets to GCP Secret Manager",
		Description: `When to run: run once when moving database-stored secrets to GCP Secret Manager (GCP Secret Manager backend only; safe while serving traffic once all Hub replicas run this release), or to repair encoded values left by an earlier release (keep the Hub's local encryption key until this completes). What it changes: serializes per secret, decodes each locally stored secret with the Hub's local key, writes it to GCP Secret Manager under the per-instance hub ID namespace, reads it back to verify, and switches the database row to Secret Manager; any secret that fails verification or changes concurrently keeps its database state and fails the run. Also decodes and rewrites Secret Manager values copied in encoded form by an earlier release. Values are never logged. Dry run: supported (decodes and checks every secret without writing or taking secret locks; rejected after completion). Re-run safety: safe to re-run; already-verified secrets are skipped.`,
		Category:    store.MaintenanceCategoryMigration,
	},
	{
		Key:         AppliedConfigTZCleanupKey,
		Title:       "Applied Config TZ Cleanup",
		Description: `Optional. Converts the TZ that older hubs saved in agent.appliedConfig.env into an explicit timezone pin (source "legacy") in one pass and reports how many agents it converted. On its own, skipping this changes nothing, because the hub already does this for each agent the next time that agent's timezone is read; it matters only relative to applied-config-env-cleanup. Safe to re-run; a second run converts 0. A re-run replaces the stored result of the previous run, including its list of adopted agents; adopted pins stay identifiable by timezone source "legacy". Order with applied-config-env-cleanup: both orders are safe. Run this first to keep every saved TZ as a pin. If applied-config-env-cleanup runs first, it removes saved TZ values that match no live plain source (for example a TZ copied in from a runtime profile or the hub default); those agents then follow the user, project or hub timezone settings instead of being pinned. A TZ that matches the agent's explicit config is kept by that cleanup and converted here.`,
		Category:    store.MaintenanceCategoryMigration,
	},
	{
		Key:         AutoExposeEnvNormalizeKey,
		Title:       "Auto-Expose Env Normalize",
		Description: `Re-derives SCION_AUTO_EXPOSE_PORTS for agents whose inline config still holds a value an older hub stamped there (the agent's create inputs do not set it). The stamp is removed from the agent's inline and applied env, then the project annotation or template value, if any, is applied exactly as reincarnate would; with neither, the agent inherits the hub default at its next start. Explicit values, agents created before create inputs were recorded, and every other env key are left untouched. A running agent's container keeps the old value until the agent is next provisioned or reincarnated. Safe to re-run; a second run changes nothing.`,
		Category:    store.MaintenanceCategoryMigration,
	},
	{
		Key:         UTCTimestampNormalizeKey,
		Title:       "UTC Timestamp Normalize",
		Description: `Rewrites stored timestamps to UTC so that ordering and paging are exact: on SQLite, every ent time column, every webchat time column except webchat_message_star.starred_at (a fixed-width column that keeps its nine fraction digits) and the times embedded in JSON fields; on Postgres, the JSON-embedded times. Tables that cannot be read because of rows written in a numeric-abbreviation zone (for example Asia/Kathmandu) are repaired automatically at hub start, after a snapshot of the database; on SQLite the hub also runs this operation once at start, after the same snapshot, when other stored timestamps are not canonical. It rewrites the remaining non-canonical values, including such rows written later. Back up the database before a manual run. Run it only on this release or later. Safe to re-run; canonical values are left untouched and values are never logged.`,
		Category:    store.MaintenanceCategoryMigration,
	},
	{
		Key:         GroupParticipantModeCleanupKey,
		Title:       "Group Conversation Participant Cleanup",
		Description: `One-time cleanup of legacy conversation participant rows. In group conversations it removes active agent participant rows whose agent's message mode does not allow group membership without a human adding the agent (none, lineage, branch, or an unrecognized mode), and rows of agents that are deleted or missing. Rows of lineage and branch agents are removed even if a human added them, because older rows do not record who added them. Project and hub mode agents, users, direct conversations and rows already left are untouched. A removed row is marked as left, as when a participant leaves. Only lineage and branch agents can be added back this way, by a human allowed to message them: scion conversation join conv:<conversation-id> agent <agent-id> (or POST /api/v1/conversations/{id}/participants); a none mode agent cannot. Report only by default: the log lists each matching conversation and agent ID and counts by reason, and a run without dryRun is still marked completed. To remove the rows, run it through the API with {"params":{"apply":"true"}}; apply must be the string "true" (a boolean true is ignored and the run only reports). Safe to re-run; a second applied run removes 0.`,
		Category:    store.MaintenanceCategoryMigration,
	},
	{
		Key:         ProjectStorageMigrateKey,
		Title:       "Project Storage Migration",
		Description: `When to run: run once before starting agents on a Hub using shared workspace storage (nfs, cloudrun-volume, or gke-shared-volume) when the project Files tab shows a migration notice (no-op on local storage). What it changes: moves legacy project workspaces (shared tree and ~/.scion/projects/<slug>), .scion config (settings.yaml, project-id, project-slug, templates/, harness-configs/; never broker records), local shared-dirs, and stopped Cloud Run agent home/secrets directories into projects/<project id>/ on shared storage, normalizes uid:gid ownership where supported, holds per-project provisioning locks while moving, and deletes the project's legacy object-storage workspace copy once migrated (keeping per-agent sync objects). Existing target files are never overwritten (conflicts are listed and sources kept as <name>.migrated-<time>), symlinks/special files are listed and skipped, and trees with no recorded project ID require API param {"params":{"adoptUnverified":"<slug>,..."}} or "true". Dry run: supported (lists the plan without changing anything; rejected after completion). Re-run safety: safe to re-run; interrupted runs resume cleanly and a second run reports moves=0.`,
		Category:    store.MaintenanceCategoryMigration,
	},
	{
		Key:         "pull-images",
		Title:       "Pull Container Images",
		Description: `When to run: run on single-node or co-located Hub hosts with a local container runtime and configured runtime.image_registry after new harness images are published. What it changes: pulls {registry}/scion-{harness}:{tag} into the Hub host's local container image cache (does not pull images on remote Runtime Brokers; running containers are unaffected until recreated). Optional API parameters: registry and tag (default latest). Dry run: not supported. Re-run safety: safe to re-run; unchanged layers are reused.`,
		Category:    store.MaintenanceCategoryOperation,
	},
	{
		Key:         "rebuild-server",
		Title:       "Rebuild Server from Git",
		Description: `When to run: run on source-tier Hubs configured with a git checkout to deploy the latest commit from the configured or selected branch. What it changes: fetches and hard-resets the configured git checkout (git reset --hard, discarding uncommitted local changes in repo_path), rebuilds web assets and the scion binary, snapshots the SQLite database and settings.yaml (skipped on Postgres), installs the binary as git-<sha12>, and restarts the Hub service (briefly interrupting connectivity). Dry run: not supported (use Check for Updates first; preflight checks block before building on errors unless explicitly forced). Re-run safety: safe to re-run; serialized with update-binary and Restart Hub (409 Conflict while another is active).`,
		Category:    store.MaintenanceCategoryOperation,
	},
	{
		Key:         "rebuild-web",
		Title:       "Rebuild Web Frontend",
		Description: `When to run: run on source-tier Hubs when only web frontend assets changed and you do not need to rebuild or restart the Go server binary. What it changes: fetches and hard-resets the configured git checkout (git reset --hard, discarding uncommitted local changes in repo_path) and runs make web to rebuild frontend assets on disk without restarting the Hub; changes take effect on the next page load. Dry run: not supported. Re-run safety: safe to re-run.`,
		Category:    store.MaintenanceCategoryOperation,
	},
	{
		Key:         "rebuild-container-binaries",
		Title:       "Rebuild Container Binaries",
		Description: `When to run: run on source-tier developer Hubs with SCION_DEV_BINARIES set after updating Go source in repo_path so newly started agent containers mount updated binaries. What it changes: runs make container-binaries in repo_path and overwrites Linux scion and sciontool binaries in .build/container/ (does not pull from git and does not restart the Hub; running containers keep their existing binaries until recreated). Dry run: not supported. Re-run safety: safe to re-run.`,
		Category:    store.MaintenanceCategoryOperation,
	},
	{
		Key:         "build-harness-config-image",
		Title:       "Build Harness Config Image",
		Description: `When to run: run from a harness config's detail page (or via API with required parameter harness_config_id) after creating or editing a harness config's bundled Dockerfile. What it changes: materializes the harness config's files and builds a container image via the local container runtime (or GCP Cloud Build when builder=cloud-build) against the configured image registry. Dry run: not supported. Re-run safety: safe to re-run; rebuilds and overwrites the target image tag.`,
		Category:    store.MaintenanceCategoryOperation,
	},
	{
		Key:         TemplateBlobGCKey,
		Title:       "Template Blob Garbage Collection",
		Description: "Deletes stored template and harness-config file blobs that no version references any more, and abandoned staged uploads, once they are older than the grace period (default 24h, minimum 1h; set the grace parameter, e.g. 48h, to change it for one run). Blobs a template or harness-config references are never deleted. The hub also runs this every hour. Safe to re-run.",
		Category:    store.MaintenanceCategoryOperation,
	},
	{
		Key:         PassthroughTranslationReviewKey,
		Title:       "Sandbox Passthrough Translation Review",
		Description: `When to run: run on Hubs with gcpIamCheckMode=enforce after broker IAM or role changes to audit cloudrun-sandbox agents whose GCP identity passthrough was translated to the broker's host service account (annotated scion.dev/gcp-identity-translated-from=passthrough with a translation service account record). What it changes: nothing in default report-only mode (including runs from the UI); via API with {"params":{"block":"true"}}, sets each failing agent's GCP identity to block, deactivates its service account assignment, and adds scion.dev/gcp-identity-review=blocked (recreate the agent to restore). Agents with error or skipped outcomes are never changed. Dry run: default mode is report-only. Re-run safety: safe to re-run.`,
		Category:    store.MaintenanceCategoryOperation,
	},
	{
		Key:         ChatStarReconcileKey,
		Title:       "Starred Messages Reconciliation",
		Description: `Checks every starred message association in batches until a full pass finds nothing to change. A star whose message moved to another conversation (a direct message promoted by an older release) is updated to the message's current conversation and project, keeping its owner and save time. A star whose owner, message, project or conversation no longer exists, or whose message or conversation was deleted, is removed. Permissions and account status are never considered, so a star hidden by an access change is kept. The hub does the same work in small steps every 10 minutes; run this to completion before enabling the starred messages experiment again after the hub ran an older release. The run fails, and should be run again, if stars were still changing after 3 full passes. Works with the experiment on or off. Takes no parameters. Safe to re-run.`,
		Category:    store.MaintenanceCategoryOperation,
	},
	{
		Key:         ChatRetentionPreviewKey,
		Title:       "Chat Retention Preview",
		Description: `When to run: run from Admin > Operations Settings > Lifecycle & Retention (Chat retention) or via API before enabling chat retention or tightening the retention window (works whether or not retention is enabled; requires hub.chat_retention). What it changes: deletes nothing; records a dry-run preview summary row in chat_retention_runs with per-project message counts only (never message IDs or content). Optional API parameter messages_retention_days ("7" to "36500") previews an alternate window. Dry run: this operation is itself a dry run. Re-run safety: safe to re-run.`,
		Category:    store.MaintenanceCategoryOperation,
	},
	{
		Key:         ChatRetentionRunKey,
		Title:       "Chat Retention Run",
		Description: `When to run: run from Admin > Operations Settings > Lifecycle & Retention (Chat retention) or via API after previewing with chat-retention-preview and taking a database backup, to drain a large retention backlog faster than the background sweep ticks (refused while disabled; requires hub.chat_retention). What it changes: permanently deletes messages from conversations/topics deleted past deleted_conversation_grace_days and messages older than the saved retention window, along with dependent rows and unreferenced attachment bytes, and records a chat_retention_runs row. Runs without per-tick time budgets (chunk pauses stay; 24h cap) after waiting for any active tick. Dry run: no dry-run flag; use chat-retention-preview first. Re-run safety: safe to re-run (idempotent).`,
		Category:    store.MaintenanceCategoryOperation,
	},
	{
		Key:         DecisionRetentionPreviewKey,
		Title:       "Decision Retention Preview",
		Description: `When to run: run from Admin > Operations Settings > Lifecycle & Retention (Decision retention) or via API before enabling settled-decision retention or changing windows/overrides (works whether or not retention is enabled; requires hub.decision_retention). What it changes: deletes nothing; records a dry-run preview summary row in decision_retention_runs with per-project decision and answer counts only (never IDs or content). Dry run: this operation is itself a dry run. Re-run safety: safe to re-run.`,
		Category:    store.MaintenanceCategoryOperation,
	},
	{
		Key:         DecisionRetentionRunKey,
		Title:       "Decision Retention Run",
		Description: `When to run: run from Admin > Operations Settings > Lifecycle & Retention (Decision retention) or via API after previewing with decision-retention-preview and taking a database backup, to drain a large settled-decision backlog (refused while disabled or with no active window; requires hub.decision_retention). What it changes: permanently deletes whole prompt messages whose decisions are all settled and inactive past their project's effective window, along with their answers, updates the decision facet summary, and records a decision_retention_runs row. Runs without per-tick time budgets (24h cap) after waiting for any active tick. Dry run: no dry-run flag; use decision-retention-preview first. Re-run safety: safe to re-run (idempotent).`,
		Category:    store.MaintenanceCategoryOperation,
	},
	{
		Key:         NFSOrphanScanKey,
		Title:       "NFS Orphan Agent Directory Scan",
		Description: `Scans mounted shared NFS project storage for orphaned agent directories (agents/<slug>/ and home-<agentID> / secrets-<agentID> children) that no live or soft-deleted-within-retention Hub agent owns, and records them in runtime_orphans with kind=nfs_tree. Report only: never deletes or modifies any file or directory. Bounded per run and stat-only (no recursive walk). Runs only when the Hub has shared project storage mounted; otherwise reports that the scan is unavailable. The Hub also runs this automatically every 24 hours. Takes no parameters. Available only while the hub.runtime_orphan_reconcile experiment is on. Safe to re-run.`,
		Category:    store.MaintenanceCategoryOperation,
	},
	{
		Key:         "update-binary",
		Title:       "Update Binary from Release",
		Description: `When to run: run from the Server Version & Updates card (or via API) on binary-tier Hubs to upgrade or downgrade to a GitHub release (daily auto-update handles routine upgrades when enabled). What it changes: downloads and verifies the target scion binary and installed Runtime Broker plugins against SHA256SUMS, snapshots the SQLite database and settings.yaml (skipped on Postgres; downgrades require SQLite and confirm_downgrade), swaps the binaries atomically, and restarts the Hub service (briefly interrupting connectivity). Dry run: not supported (use Check for Updates first; preflight and downgrade-floor checks refuse invalid targets before installing). Re-run safety: safe to re-run; refuses the already-running version and serializes with rebuild-server and Restart Hub (409 Conflict while another is active).`,
		Category:    store.MaintenanceCategoryOperation,
	},
}

// ============================================================================
// Conversions
// ============================================================================

func entMaintenanceOpToStore(e *ent.MaintenanceOperation) *store.MaintenanceOperation {
	return &store.MaintenanceOperation{
		ID:                e.ID.String(),
		Key:               e.Key,
		Title:             e.Title,
		Description:       e.Description,
		Category:          e.Category,
		Status:            e.Status,
		CreatedAt:         e.Created,
		StartedAt:         e.StartedAt,
		CompletedAt:       e.CompletedAt,
		StartedBy:         e.StartedBy,
		ClaimedByInstance: e.ClaimedByInstance,
		Result:            e.Result,
		Metadata:          e.Metadata,
	}
}

func entMaintenanceRunToStore(e *ent.MaintenanceOperationRun) *store.MaintenanceOperationRun {
	return &store.MaintenanceOperationRun{
		ID:                e.ID.String(),
		OperationKey:      e.OperationKey,
		Status:            e.Status,
		StartedAt:         e.StartedAt,
		CompletedAt:       e.CompletedAt,
		StartedBy:         e.StartedBy,
		ClaimedByInstance: e.ClaimedByInstance,
		Result:            e.Result,
		Log:               e.Log,
	}
}

// ============================================================================
// Seed
// ============================================================================

// retiredMaintenanceOperationKeys lists built-in maintenance operation keys
// that have been retired (for example, converted to automatic boot migrations)
// and should be pruned from existing databases during
// SeedMaintenanceOperations. Pruning uses an explicit KeyIn list rather than
// KeyNotIn(defaultSeedOperations) so that an older replica booting during an
// HA rolling upgrade cannot delete newly introduced operations.
var retiredMaintenanceOperationKeys = []string{
	"applied-config-env-cleanup",
}

// SeedMaintenanceOperations inserts the built-in operations and migrations that
// are missing from the store, prunes any explicitly retired operation keys, and
// syncs the title and description of existing built-in rows to the current Go
// catalog without touching other row state (status, timestamps, actor, claim,
// result, metadata, or run history). It is idempotent and replaces the SQLite
// randomblob() UUID seeds with Go-side ids generated by the Ent default.
//
// Existing keys are skipped with INSERT ... ON CONFLICT (key) DO NOTHING
// rather than by swallowing every constraint error, so an existing key is
// skipped without masking any other constraint violation. It also stays safe
// if two seeders do race (e.g. on SQLite, or outside Migrate's advisory lock,
// which already serializes seeding on Postgres).
//
// CreateBulk, not a single-row Create: ent's single-row Create+OnConflict
// reads the row back via RETURNING and fails with sql.ErrNoRows when DO
// NOTHING skips the insert, while CreateBulk's read-back accepts zero returned
// rows (same reason as armLaunchReaper in launch_reaper.go).
func (s *MaintenanceStore) SeedMaintenanceOperations(ctx context.Context) error {
	if len(defaultSeedOperations) == 0 {
		return nil
	}
	builders := make([]*ent.MaintenanceOperationCreate, 0, len(defaultSeedOperations))
	for _, op := range defaultSeedOperations {
		// ID is intentionally left unset so the Ent schema default (uuid.New)
		// mints it — the Go replacement for the SQLite randomblob() seed.
		builders = append(builders, s.client.MaintenanceOperation.Create().
			SetKey(op.Key).
			SetTitle(op.Title).
			SetDescription(op.Description).
			SetCategory(op.Category).
			SetStatus(store.MaintenanceStatusPending))
	}
	// Must stay Exec, never Save: when DO NOTHING skips rows, RETURNING yields
	// fewer ids than builders and ent assigns them to the nodes by position,
	// so Save would hand back nodes carrying the wrong ids.
	if err := s.client.MaintenanceOperation.CreateBulk(builders...).
		OnConflictColumns(maintenanceoperation.FieldKey).
		DoNothing().
		Exec(ctx); err != nil {
		return err
	}
	if len(retiredMaintenanceOperationKeys) > 0 {
		if _, err := s.client.MaintenanceOperation.Delete().
			Where(maintenanceoperation.KeyIn(retiredMaintenanceOperationKeys...)).
			Exec(ctx); err != nil {
			return err
		}
	}
	if err := s.reopenPreDecodeSecretMigration(ctx); err != nil {
		return err
	}
	return s.syncMaintenanceOperationCatalog(ctx)
}

// syncMaintenanceOperationCatalog updates the stored title and description of
// every built-in operation whose persisted text differs from
// defaultSeedOperations, leaving all other row fields (status, timestamps,
// actor, claim, result, metadata, created) and run history untouched.
//
// It runs after reopenPreDecodeSecretMigration so the one-time pre-decode
// description marker is checked and reopened before its text is overwritten.
func (s *MaintenanceStore) syncMaintenanceOperationCatalog(ctx context.Context) error {
	existing, err := s.client.MaintenanceOperation.Query().
		Select(
			maintenanceoperation.FieldKey,
			maintenanceoperation.FieldTitle,
			maintenanceoperation.FieldDescription,
		).
		All(ctx)
	if err != nil {
		return fmt.Errorf("reading maintenance operations for catalog sync: %w", mapError(err))
	}
	byKey := make(map[string]*ent.MaintenanceOperation, len(existing))
	for _, row := range existing {
		byKey[row.Key] = row
	}
	for _, op := range defaultSeedOperations {
		row, ok := byKey[op.Key]
		if !ok || (row.Title == op.Title && row.Description == op.Description) {
			continue
		}
		if _, err := s.client.MaintenanceOperation.Update().
			Where(
				maintenanceoperation.KeyEQ(op.Key),
				maintenanceoperation.Or(
					maintenanceoperation.TitleNEQ(op.Title),
					maintenanceoperation.DescriptionNEQ(op.Description),
				),
			).
			SetTitle(op.Title).
			SetDescription(op.Description).
			Save(ctx); err != nil {
			return fmt.Errorf("syncing maintenance operation %q catalog text: %w", op.Key, mapError(err))
		}
	}
	return nil
}

// reopenPreDecodeSecretMigration runs once per database, the first time a
// release with the decoding secret-hub-id-migration starts on it. A row
// still carrying SecretHubIDMigrationPreDecodeDescription gets the current
// description, and if that earlier migration had completed, the row is
// also moved back to pending, without the earlier run's start, end,
// starter and result: the earlier run may have left encoded values
// in Secret Manager, so the panel must offer the migration (and its dry
// run) again. Nothing runs automatically. A running or failed row keeps
// its status. Once the description is replaced the marker is gone, so a
// later start changes nothing.
func (s *MaintenanceStore) reopenPreDecodeSecretMigration(ctx context.Context) error {
	var current string
	for _, op := range defaultSeedOperations {
		if op.Key == SecretHubIDMigrationKey {
			current = op.Description
		}
	}
	if current == "" || current == SecretHubIDMigrationPreDecodeDescription {
		return nil
	}
	if _, err := s.client.MaintenanceOperation.Update().
		Where(
			maintenanceoperation.KeyEQ(SecretHubIDMigrationKey),
			maintenanceoperation.DescriptionEQ(SecretHubIDMigrationPreDecodeDescription),
			maintenanceoperation.StatusEQ(store.MaintenanceStatusCompleted),
		).
		SetStatus(store.MaintenanceStatusPending).
		ClearStartedAt().
		ClearCompletedAt().
		ClearStartedBy().
		ClearResult().
		SetDescription(current).
		Save(ctx); err != nil {
		return fmt.Errorf("reopening the secret migration: %w", mapError(err))
	}
	if _, err := s.client.MaintenanceOperation.Update().
		Where(
			maintenanceoperation.KeyEQ(SecretHubIDMigrationKey),
			maintenanceoperation.DescriptionEQ(SecretHubIDMigrationPreDecodeDescription),
		).
		SetDescription(current).
		Save(ctx); err != nil {
		return fmt.Errorf("updating the secret migration description: %w", mapError(err))
	}
	return nil
}

// ============================================================================
// Maintenance Operation Operations
// ============================================================================

// ListMaintenanceOperations returns all registered operations and migrations.
func (s *MaintenanceStore) ListMaintenanceOperations(ctx context.Context) ([]store.MaintenanceOperation, error) {
	entities, err := s.client.MaintenanceOperation.Query().
		Order(
			maintenanceoperation.ByCategory(),
			maintenanceoperation.ByCreated(),
		).
		All(ctx)
	if err != nil {
		return nil, err
	}
	ops := make([]store.MaintenanceOperation, 0, len(entities))
	for _, e := range entities {
		ops = append(ops, *entMaintenanceOpToStore(e))
	}
	return ops, nil
}

// GetMaintenanceOperation returns a single operation by key.
func (s *MaintenanceStore) GetMaintenanceOperation(ctx context.Context, key string) (*store.MaintenanceOperation, error) {
	e, err := s.client.MaintenanceOperation.Query().
		Where(maintenanceoperation.KeyEQ(key)).
		Only(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return entMaintenanceOpToStore(e), nil
}

// UpdateMaintenanceOperation updates an operation's status and result fields.
func (s *MaintenanceStore) UpdateMaintenanceOperation(ctx context.Context, op *store.MaintenanceOperation) error {
	update := s.client.MaintenanceOperation.Update().
		Where(maintenanceoperation.KeyEQ(op.Key)).
		SetStatus(op.Status).
		SetStartedBy(op.StartedBy).
		SetClaimedByInstance(op.ClaimedByInstance).
		SetResult(op.Result).
		SetMetadata(op.Metadata)

	if op.StartedAt != nil {
		update.SetStartedAt(*op.StartedAt)
	} else {
		update.ClearStartedAt()
	}
	if op.CompletedAt != nil {
		update.SetCompletedAt(*op.CompletedAt)
	} else {
		update.ClearCompletedAt()
	}

	n, err := update.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// ClaimMaintenanceOperationRunning atomically transitions a maintenance
// operation to "running" only if it is not already "running" (and, when
// allowCompleted is false, not already "completed"), recording instanceID as
// the claiming hub instance.
func (s *MaintenanceStore) ClaimMaintenanceOperationRunning(ctx context.Context, key, startedBy, instanceID string, startedAt time.Time, allowCompleted bool) error {
	update := s.client.MaintenanceOperation.Update().
		Where(
			maintenanceoperation.KeyEQ(key),
			maintenanceoperation.StatusNEQ(store.MaintenanceStatusRunning),
		)
	if !allowCompleted {
		update = update.Where(maintenanceoperation.StatusNEQ(store.MaintenanceStatusCompleted))
	}

	n, err := update.
		SetStatus(store.MaintenanceStatusRunning).
		SetStartedBy(startedBy).
		SetClaimedByInstance(instanceID).
		SetStartedAt(startedAt).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		exists, existsErr := s.client.MaintenanceOperation.Query().
			Where(maintenanceoperation.KeyEQ(key)).
			Exist(ctx)
		if existsErr != nil {
			return mapError(existsErr)
		}
		if !exists {
			return store.ErrNotFound
		}
		return store.ErrVersionConflict
	}
	return nil
}

// FinishMaintenanceOperation conditionally records the terminal outcome of a
// running maintenance operation only if it is still "running" and owned by
// ownerInstanceID, clearing claimed_by_instance.
func (s *MaintenanceStore) FinishMaintenanceOperation(ctx context.Context, op *store.MaintenanceOperation, ownerInstanceID string) error {
	update := s.client.MaintenanceOperation.Update().
		Where(
			maintenanceoperation.KeyEQ(op.Key),
			maintenanceoperation.StatusEQ(store.MaintenanceStatusRunning),
			maintenanceoperation.ClaimedByInstanceEQ(ownerInstanceID),
		).
		SetStatus(op.Status).
		SetStartedBy(op.StartedBy).
		SetClaimedByInstance("").
		SetResult(op.Result).
		SetMetadata(op.Metadata)

	if op.StartedAt != nil {
		update.SetStartedAt(*op.StartedAt)
	} else {
		update.ClearStartedAt()
	}
	if op.CompletedAt != nil {
		update.SetCompletedAt(*op.CompletedAt)
	} else {
		update.ClearCompletedAt()
	}

	n, err := update.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		exists, existsErr := s.client.MaintenanceOperation.Query().
			Where(maintenanceoperation.KeyEQ(op.Key)).
			Exist(ctx)
		if existsErr != nil {
			return mapError(existsErr)
		}
		if !exists {
			return store.ErrNotFound
		}
		return store.ErrVersionConflict
	}
	return nil
}

// ============================================================================
// Maintenance Operation Run Operations
// ============================================================================

// CreateMaintenanceRun inserts a new run record.
func (s *MaintenanceStore) CreateMaintenanceRun(ctx context.Context, run *store.MaintenanceOperationRun) error {
	create := s.client.MaintenanceOperationRun.Create().
		SetOperationKey(run.OperationKey).
		SetStatus(run.Status).
		SetLog(run.Log)

	if run.ID != "" {
		uid, err := parseUUID(run.ID)
		if err != nil {
			return err
		}
		create.SetID(uid)
	}
	if !run.StartedAt.IsZero() {
		create.SetStartedAt(run.StartedAt)
	}
	if run.CompletedAt != nil {
		create.SetCompletedAt(*run.CompletedAt)
	}
	if run.StartedBy != "" {
		create.SetStartedBy(run.StartedBy)
	}
	if run.ClaimedByInstance != "" {
		create.SetClaimedByInstance(run.ClaimedByInstance)
	}
	if run.Result != "" {
		create.SetResult(run.Result)
	}

	created, err := create.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	run.ID = created.ID.String()
	run.StartedAt = created.StartedAt
	if run.Status == "" {
		run.Status = created.Status
	}
	return nil
}

// UpdateMaintenanceRun updates a run's status, result, and log.
func (s *MaintenanceStore) UpdateMaintenanceRun(ctx context.Context, run *store.MaintenanceOperationRun) error {
	uid, err := parseUUID(run.ID)
	if err != nil {
		return err
	}

	update := s.client.MaintenanceOperationRun.Update().
		Where(maintenanceoperationrun.IDEQ(uid)).
		SetStatus(run.Status).
		SetResult(run.Result).
		SetLog(run.Log)

	if run.CompletedAt != nil {
		update.SetCompletedAt(*run.CompletedAt)
	} else {
		update.ClearCompletedAt()
	}

	n, err := update.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// UpdateRunningMaintenanceRun conditionally updates an in-progress run's
// result and log only if it is still "running" and owned by ownerInstanceID,
// without modifying status, completed_at, or claimed_by_instance.
func (s *MaintenanceStore) UpdateRunningMaintenanceRun(ctx context.Context, run *store.MaintenanceOperationRun, ownerInstanceID string) error {
	uid, err := parseUUID(run.ID)
	if err != nil {
		return err
	}

	n, err := s.client.MaintenanceOperationRun.Update().
		Where(
			maintenanceoperationrun.IDEQ(uid),
			maintenanceoperationrun.StatusEQ(store.MaintenanceStatusRunning),
			maintenanceoperationrun.ClaimedByInstanceEQ(ownerInstanceID),
		).
		SetResult(run.Result).
		SetLog(run.Log).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		exists, existsErr := s.client.MaintenanceOperationRun.Query().
			Where(maintenanceoperationrun.IDEQ(uid)).
			Exist(ctx)
		if existsErr != nil {
			return mapError(existsErr)
		}
		if !exists {
			return store.ErrNotFound
		}
		return store.ErrVersionConflict
	}
	return nil
}

// MarkMaintenanceRunRestarting conditionally transitions a maintenance run
// from "running" to "restarting" only if it is still "running" and owned by
// ownerInstanceID, updating result and log while keeping claimed_by_instance.
func (s *MaintenanceStore) MarkMaintenanceRunRestarting(ctx context.Context, run *store.MaintenanceOperationRun, ownerInstanceID string) error {
	uid, err := parseUUID(run.ID)
	if err != nil {
		return err
	}

	n, err := s.client.MaintenanceOperationRun.Update().
		Where(
			maintenanceoperationrun.IDEQ(uid),
			maintenanceoperationrun.StatusEQ(store.MaintenanceStatusRunning),
			maintenanceoperationrun.ClaimedByInstanceEQ(ownerInstanceID),
		).
		SetStatus(store.MaintenanceStatusRestarting).
		SetResult(run.Result).
		SetLog(run.Log).
		Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		exists, existsErr := s.client.MaintenanceOperationRun.Query().
			Where(maintenanceoperationrun.IDEQ(uid)).
			Exist(ctx)
		if existsErr != nil {
			return mapError(existsErr)
		}
		if !exists {
			return store.ErrNotFound
		}
		return store.ErrVersionConflict
	}
	return nil
}

// FinishMaintenanceRun conditionally records the terminal outcome of an
// in-flight ("running" or "restarting") maintenance run only if it is still
// owned by ownerInstanceID, clearing claimed_by_instance.
func (s *MaintenanceStore) FinishMaintenanceRun(ctx context.Context, run *store.MaintenanceOperationRun, ownerInstanceID string) error {
	uid, err := parseUUID(run.ID)
	if err != nil {
		return err
	}

	update := s.client.MaintenanceOperationRun.Update().
		Where(
			maintenanceoperationrun.IDEQ(uid),
			maintenanceoperationrun.StatusIn(store.MaintenanceStatusRunning, store.MaintenanceStatusRestarting),
			maintenanceoperationrun.ClaimedByInstanceEQ(ownerInstanceID),
		).
		SetStatus(run.Status).
		SetClaimedByInstance("").
		SetResult(run.Result).
		SetLog(run.Log)

	if run.CompletedAt != nil {
		update.SetCompletedAt(*run.CompletedAt)
	} else {
		update.ClearCompletedAt()
	}

	n, err := update.Save(ctx)
	if err != nil {
		return mapError(err)
	}
	if n == 0 {
		exists, existsErr := s.client.MaintenanceOperationRun.Query().
			Where(maintenanceoperationrun.IDEQ(uid)).
			Exist(ctx)
		if existsErr != nil {
			return mapError(existsErr)
		}
		if !exists {
			return store.ErrNotFound
		}
		return store.ErrVersionConflict
	}
	return nil
}

// GetMaintenanceRun returns a single run by ID.
func (s *MaintenanceStore) GetMaintenanceRun(ctx context.Context, id string) (*store.MaintenanceOperationRun, error) {
	uid, err := parseGetID(id)
	if err != nil {
		return nil, err
	}
	e, err := s.client.MaintenanceOperationRun.Get(ctx, uid)
	if err != nil {
		return nil, mapError(err)
	}
	return entMaintenanceRunToStore(e), nil
}

// ListMaintenanceRuns returns runs for a given operation key, ordered by
// started_at DESC.
func (s *MaintenanceStore) ListMaintenanceRuns(ctx context.Context, operationKey string, limit int) ([]store.MaintenanceOperationRun, error) {
	if limit <= 0 {
		limit = 20
	}
	entities, err := s.client.MaintenanceOperationRun.Query().
		Where(maintenanceoperationrun.OperationKeyEQ(operationKey)).
		Order(maintenanceoperationrun.ByStartedAt(entsql.OrderDesc())).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, err
	}
	runs := make([]store.MaintenanceOperationRun, 0, len(entities))
	for _, e := range entities {
		runs = append(runs, *entMaintenanceRunToStore(e))
	}
	return runs, nil
}

// hubInstanceHasFeature reports whether a hub_instances stats payload decodes
// cleanly and advertises feature. Missing or unparseable stats conservatively
// return false (treated as lacking the feature).
func hubInstanceHasFeature(raw json.RawMessage, feature string) bool {
	if len(raw) == 0 {
		return false
	}
	var stats api.HubInstanceStats
	if err := json.Unmarshal(raw, &stats); err != nil {
		return false
	}
	for _, f := range stats.Features {
		if f == feature {
			return true
		}
	}
	return false
}

// liveHubInstanceSet computes the set of live hub instance IDs from the rows
// returned by ListHubInstances at store clock now, and reports whether any
// live instance other than selfID lacks HubInstanceFeatureMaintenanceClaimOwnerV1
// (including rows with missing or unparseable stats). An instance is live iff
// stopped_at is null and now - last_seen <= staleAfter.
func liveHubInstanceSet(rows []store.HubInstance, now time.Time, selfID string, staleAfter time.Duration) (map[string]struct{}, bool) {
	live := make(map[string]struct{}, len(rows))
	otherLiveLacksOwnerToken := false
	for _, r := range rows {
		if r.StoppedAt == nil && now.Sub(r.LastSeen) <= staleAfter {
			live[r.ID] = struct{}{}
			if r.ID != selfID && !hubInstanceHasFeature(r.Stats, api.HubInstanceFeatureMaintenanceClaimOwnerV1) {
				otherLiveLacksOwnerToken = true
			}
		}
	}
	return live, otherLiveLacksOwnerToken
}

// maintenanceOwnerLive reports whether ownerID is live according to the
// hub_instances snapshot. The sweeper's own instance ID (selfID, when
// non-empty) is always treated as live because the caller is running now (even
// before its first registry tick or if a heartbeat write was delayed). Empty
// ownerID (legacy row written by an older binary) is treated as live only while
// some other live hub instance lacks HubInstanceFeatureMaintenanceClaimOwnerV1,
// protecting mixed-version rolling upgrades while letting multi-hub steady
// state recover orphaned legacy rows once all live hubs are upgraded.
func maintenanceOwnerLive(ownerID, selfID string, liveOwners map[string]struct{}, otherLiveLacksOwnerToken bool) bool {
	if ownerID == "" {
		return otherLiveLacksOwnerToken
	}
	if selfID != "" && ownerID == selfID {
		return true
	}
	_, ok := liveOwners[ownerID]
	return ok
}

// AbortRunningMaintenanceOps transitions stalled "running" operation runs to
// "failed" and resets stalled "running" migrations back to "pending" so they
// can be retried, skipping rows whose claiming hub instance is still live
// according to hub_instances (stopped_at IS NULL and now - last_seen <=
// staleAfter on the store clock). Called at server startup and by the periodic
// maintenance-claim-reaper singleton.
//
// Each update is conditional on the claimed_by_instance value read (so a fresh
// claim made in between is never reset) and clears claimed_by_instance.
//
// Residual risk (accepted): a hub declared stale while its executor is still
// running can lead to a second run; FinishMaintenanceOperation /
// FinishMaintenanceRun fencing stops the first run's outcome from overwriting
// the second's, and migrations are expected to be idempotent.
//
// A run whose Result is a JSON object keeps its keys (what the run recorded
// before the restart, for example a checkpoint) and gains "error" (the
// abort text) and "aborted": true; any other Result is replaced by the
// abort text alone. Each run is updated on its own, only while it is still
// running and its Result is the one read, so a Result written in between is
// never overwritten: the run is then read again and updated once more if it
// is still running (a run that changes again is left for the next sweep, with
// a warning). The returned run count is the number of those updates
// that matched.
func (s *MaintenanceStore) AbortRunningMaintenanceOps(ctx context.Context, selfID string, staleAfter time.Duration) (store.MaintenanceAbortResult, error) {
	if staleAfter <= 0 {
		staleAfter = store.DefaultHubInstanceStaleAfter
	}

	instances, storeNow, err := NewHubInstanceStore(s.client).ListHubInstances(ctx, staleAfter)
	if err != nil {
		return store.MaintenanceAbortResult{}, err
	}
	liveOwners, otherLive := liveHubInstanceSet(instances, storeNow, selfID, staleAfter)
	skippedOwnerSet := make(map[string]struct{})
	recordSkippedOwner := func(owner string) {
		if owner == "" {
			skippedOwnerSet["(legacy)"] = struct{}{}
			return
		}
		skippedOwnerSet[owner] = struct{}{}
	}

	var res store.MaintenanceAbortResult

	runningRuns, err := s.client.MaintenanceOperationRun.Query().
		Where(maintenanceoperationrun.StatusEQ(store.MaintenanceStatusRunning)).
		Select(
			maintenanceoperationrun.FieldID,
			maintenanceoperationrun.FieldResult,
			maintenanceoperationrun.FieldClaimedByInstance,
		).
		All(ctx)
	if err != nil {
		return res, err
	}
	for _, r := range runningRuns {
		if maintenanceOwnerLive(r.ClaimedByInstance, selfID, liveOwners, otherLive) {
			res.SkippedRuns++
			recordSkippedOwner(r.ClaimedByInstance)
			continue
		}
		n, err := s.abortRunningRun(ctx, r.ID, r.Result, r.ClaimedByInstance, storeNow)
		if err != nil {
			return res, err
		}
		if n == 0 {
			// The run finished, its owner changed, or its Result changed after it was read.
			cur, err := s.client.MaintenanceOperationRun.Query().
				Where(
					maintenanceoperationrun.IDEQ(r.ID),
					maintenanceoperationrun.StatusEQ(store.MaintenanceStatusRunning),
				).
				Select(
					maintenanceoperationrun.FieldID,
					maintenanceoperationrun.FieldResult,
					maintenanceoperationrun.FieldClaimedByInstance,
				).
				Only(ctx)
			switch {
			case ent.IsNotFound(err):
				// No longer running: nothing to abort.
			case err != nil:
				return res, err
			case maintenanceOwnerLive(cur.ClaimedByInstance, selfID, liveOwners, otherLive):
				res.SkippedRuns++
				recordSkippedOwner(cur.ClaimedByInstance)
			default:
				if n, err = s.abortRunningRun(ctx, cur.ID, cur.Result, cur.ClaimedByInstance, storeNow); err != nil {
					return res, err
				}
				if n == 0 {
					// Changed again after the re-read: left running for the
					// next sweep to abort.
					slog.Warn("maintenance run changed while being aborted; left for the next sweep", "run_id", r.ID.String())
				}
			}
		}
		res.Runs += int64(n)
	}

	runningMigrations, err := s.client.MaintenanceOperation.Query().
		Where(
			maintenanceoperation.StatusEQ(store.MaintenanceStatusRunning),
			maintenanceoperation.CategoryEQ(store.MaintenanceCategoryMigration),
		).
		Select(
			maintenanceoperation.FieldID,
			maintenanceoperation.FieldKey,
			maintenanceoperation.FieldClaimedByInstance,
		).
		All(ctx)
	if err != nil {
		return res, err
	}
	for _, m := range runningMigrations {
		if maintenanceOwnerLive(m.ClaimedByInstance, selfID, liveOwners, otherLive) {
			res.SkippedMigrations++
			recordSkippedOwner(m.ClaimedByInstance)
			continue
		}
		n, err := s.client.MaintenanceOperation.Update().
			Where(
				maintenanceoperation.KeyEQ(m.Key),
				maintenanceoperation.StatusEQ(store.MaintenanceStatusRunning),
				maintenanceoperation.ClaimedByInstanceEQ(m.ClaimedByInstance),
			).
			SetStatus(store.MaintenanceStatusPending).
			ClearStartedAt().
			ClearCompletedAt().
			SetResult(abortResult).
			SetClaimedByInstance("").
			Save(ctx)
		if err != nil {
			return res, err
		}
		res.Migrations += int64(n)
	}

	if len(skippedOwnerSet) > 0 {
		res.LiveOwners = make([]string, 0, len(skippedOwnerSet))
		for owner := range skippedOwnerSet {
			res.LiveOwners = append(res.LiveOwners, owner)
		}
		sort.Strings(res.LiveOwners)
	}

	return res, nil
}

// abortRunningRun marks run id failed with the abort Result built from
// result, only while the run is still running, still owned by owner, and its
// Result is still result. It clears claimed_by_instance and returns the number
// of rows updated (0 or 1).
func (s *MaintenanceStore) abortRunningRun(ctx context.Context, id uuid.UUID, result, owner string, now time.Time) (int, error) {
	resultIs := maintenanceoperationrun.ResultEQ(result)
	if result == "" {
		// An unset Result reads as "" whether the column is NULL or empty.
		resultIs = maintenanceoperationrun.Or(maintenanceoperationrun.ResultIsNil(), maintenanceoperationrun.ResultEQ(""))
	}
	return s.client.MaintenanceOperationRun.Update().
		Where(
			maintenanceoperationrun.IDEQ(id),
			maintenanceoperationrun.StatusEQ(store.MaintenanceStatusRunning),
			maintenanceoperationrun.ClaimedByInstanceEQ(owner),
			resultIs,
		).
		SetStatus(store.MaintenanceStatusFailed).
		SetCompletedAt(now).
		SetResult(abortedRunResult(result)).
		SetClaimedByInstance("").
		Save(ctx)
}

// abortedRunResult is the Result of a run aborted by a restart, given the
// Result it had: a JSON object keeps its keys, with "error" set to the
// abort text and "aborted" to true; anything else becomes abortResult.
func abortedRunResult(prev string) string {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(prev), &obj); err != nil || obj == nil {
		return abortResult
	}
	obj["error"] = abortTextJSON
	obj["aborted"] = json.RawMessage("true")
	out, err := json.Marshal(obj)
	if err != nil {
		return abortResult
	}
	return string(out)
}
