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

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// migrationsSectionName is the hub_settings section used to track data
// migration state. The underscore prefix marks it as internal, following
// the _meta sentinel precedent (cmd/server_foreground.go:2078).
const migrationsSectionName = "_migrations"

// MigrationName is a typed constant for migration identifiers, so that a
// typo in a migration name is a compile error rather than a silent no-op
// that produces a permanent livelock (marker never written, migration
// retries every boot, making no progress).
type MigrationName string

const (
	MigrationDMKey                         MigrationName = "dm_key_migration"
	MigrationBackfill                      MigrationName = "message_backfill"
	MigrationGroupRefRepair                MigrationName = "group_ref_repair"
	MigrationWorkspaceModeLabel            MigrationName = "workspace_mode_label_backfill"
	MigrationBrokerOwnershipBackfill       MigrationName = "broker_ownership_backfill"
	MigrationNonAgentDispatchStateBackfill MigrationName = "non_agent_dispatch_state_backfill"
	// MigrationBrokerQuotaBindingsToSettings is the one-shot migration that
	// copies existing max_agents_per_broker entitlement bindings
	// (scopeType=broker) into the broker_settings table (ptone/scion#2061
	// P2-D4, ptone/scion#2063 items 2 and 3). See
	// cmd/boot_broker_quota_bindings_to_settings.go.
	MigrationBrokerQuotaBindingsToSettings MigrationName = "broker_quota_bindings_to_settings"
	// MigrationEmptyPerAgentLegacyReport is the one-shot, read-only report
	// of pre-#2703 non-git projects whose workspace-mode label now resolves
	// to empty-per-agent. See cmd/boot_empty_per_agent_report.go.
	MigrationEmptyPerAgentLegacyReport MigrationName = "empty_per_agent_legacy_report"
	// MigrationUTCTimestampRepair records that the boot-time repair of
	// unreadable SQLite timestamps completed. It only records completion:
	// the probe runs on every boot regardless. See
	// cmd/boot_utc_timestamp_repair.go.
	MigrationUTCTimestampRepair MigrationName = "utc_timestamp_repair"
	// MigrationRunIntentBackfill is the one-shot migration that sets
	// agents.run_intent for rows that predate the column. See
	// cmd/boot_run_intent_backfill.go.
	MigrationRunIntentBackfill MigrationName = "run_intent_backfill"
	// MigrationSAAssignmentLegacyBackfill is the one-shot migration that
	// records the missing service-account assignment row for legacy
	// assign-mode agents. See cmd/boot_sa_assignment_legacy_backfill.go.
	MigrationSAAssignmentLegacyBackfill MigrationName = "sa_assignment_legacy_backfill"
	// MigrationUserSecretAttributionRepair is the one-shot migration that
	// moves created_by on legacy agent-captured user secrets from
	// "agent:<uuid>" to the scope owner. See
	// cmd/boot_user_secret_attribution_repair.go.
	MigrationUserSecretAttributionRepair MigrationName = "user_secret_attribution_repair"
	// MigrationTriggerInstallationAgentRoleBackfill is the one-shot migration
	// that backfills empty agentRole on pre-existing installation-token
	// dispatch_agent triggers (ptone/scion#9837). See
	// cmd/boot_trigger_installation_role_backfill.go.
	MigrationTriggerInstallationAgentRoleBackfill MigrationName = "trigger_installation_agent_role_backfill"
	// MigrationAppliedConfigEnvCleanup is the one-shot boot migration that
	// adopts legacy TZ env values and strips leaked/secret/non-allowlisted env
	// keys from agent AppliedConfig and terminal reincarnation snapshots
	// (ptone/scion#11174). See cmd/boot_applied_config_env_cleanup.go.
	MigrationAppliedConfigEnvCleanup MigrationName = "applied_config_env_cleanup"
	// MigrationLegacyEmbeddedBrokerLinks is the one-shot boot migration that
	// carries project provider links (and matching default broker pointers)
	// from retired Hub-managed legacy embedded Runtime Broker row(s) to the
	// newly activated co-located flat Runtime Broker on flat-broker upgrade
	// (ptone/scion#12483). See cmd/boot_legacy_embedded_broker_links.go.
	MigrationLegacyEmbeddedBrokerLinks MigrationName = "legacy_embedded_broker_links"
)

// migrationMarker records the completion state of a single migration.
//
// A marker with a non-nil CompletedAt means the migration's full pass
// completed without a run-level failure. Row-level refusals (deterministic,
// non-retryable per-row outcomes) are counted in Residuals but do not
// prevent marker creation — M-1' distinguishes "the pass did not happen"
// from "the pass happened and some rows are permanent non-participants."
type migrationMarker struct {
	CompletedAt *time.Time `json:"completed_at"`        // nil => not yet complete
	Residuals   int        `json:"residuals,omitempty"` // row-level refusals (permanent, non-retryable)
}

// backfillMarker records the per-project progress of the message backfill
// migration (design §4.5). It extends migrationMarker with a list of
// projects whose backfill pass has completed.
//
// Lifecycle:
//   - Each project that completes a full pass (M-1': run-level success;
//     row refusals do NOT disqualify) is appended to ProjectsDone and
//     persisted immediately, so progress survives a crash or budget
//     exhaustion.
//   - When every enumerated project is in ProjectsDone, CompletedAt is set
//     and ProjectsDone is cleared (bounded growth). Subsequent boots do a
//     single marker read.
type backfillMarker struct {
	CompletedAt  *time.Time `json:"completed_at"`            // nil => not yet complete
	Residuals    int        `json:"residuals,omitempty"`     // aggregate row-level refusals
	ProjectsDone []string   `json:"projects_done,omitempty"` // projects whose pass completed

	// PermanentResidual is the measured count of messages that remain
	// unbackfilled after a complete pass. It is accumulated per-project
	// during the pass:
	//
	//   PermanentResidual += CountUnbackfilledMessages(pid)
	//
	// This is a pure measurement — no tallies are subtracted. The measured
	// term is drawn from the same population the global live counter
	// measures (CountUnbackfilledMessages("")), so at steady state the two
	// agree by construction and actionable reaches zero exactly, not via
	// the clamp (design §4.8 second correction).
	//
	// M9: a nil pointer means the field is absent (pre-M9 marker format).
	// A completed marker with PermanentResidual == nil is treated as
	// incomplete and triggers a one-time re-run (design §4.8, pre-M9
	// marker handling).
	PermanentResidual *int `json:"permanent_residual,omitempty"`

	// TransientFailures is the tallied count of write and resolution
	// failures observed during the backfill pass. Despite the field name,
	// these are NOT transient — they include deterministic authorization
	// refusals (e.g. participant validation on direct conversations).
	// The JSON field name is preserved for marker format compatibility.
	//
	// Reported as a separate WARN line ("Post-derivation failures") with
	// NO remedy string: advertising "scion server backfill" for a
	// deterministic refusal is DEF-111's exact shape (a warning whose
	// remedy cannot reduce it).
	//
	// Never subtracted from the measured PermanentResidual — mixing
	// tallies and measurements was the root cause of the off-by-24
	// (design §4.8 second correction).
	TransientFailures int `json:"transient_failures,omitempty"`
}

// IsMigrationComplete returns true if the named migration has a completion
// marker with a non-nil CompletedAt timestamp. A missing _migrations section,
// a malformed document, or a missing/null CompletedAt are all treated as
// "not complete" — which means the migration will be retried, and that is
// always the safe direction.
func IsMigrationComplete(ctx context.Context, s store.Store, name MigrationName) (bool, error) {
	_, raw, err := loadMigrationsDoc(ctx, s)
	if err != nil {
		return false, err
	}
	if raw == nil {
		return false, nil
	}

	entry, ok := raw[string(name)]
	if !ok {
		return false, nil
	}

	var marker migrationMarker
	if err := json.Unmarshal(entry, &marker); err != nil {
		return false, nil // malformed entry: safe direction is retry
	}
	return marker.CompletedAt != nil, nil
}

// MarkMigrationComplete records that the named migration's full pass completed.
//
// This helper is intentionally generic: it records a completion timestamp and
// an associated residual count without making the write-or-not policy decision.
// The caller is responsible for deciding whether to call this function —
// typically: do not call on a run-level error (context cancelled, store
// unavailable), do call even when there are row-level refusals (which are
// deterministic and non-retryable). The residuals parameter records how many
// rows were refused, for diagnostic reporting.
//
// Returns ErrUnknownMigration if name is not a recognised MigrationName.
// This is a backstop; the typed constant should prevent this at compile time.
//
// The write is an unconditional upsert (expectedRevision = -1), which is
// conflict-safe on its own merits. This matters because the advisory lock
// is a no-op on SQLite (design F5), so the marker write must not depend on
// the lock for correctness.
//
// Unknown keys in the persisted document are preserved across read-modify-write
// cycles. A newer binary may write markers that an older binary does not know
// about; the older binary must not silently delete them.
func MarkMigrationComplete(ctx context.Context, s store.Store, name MigrationName, residuals int) error {
	if !isKnownMigration(name) {
		return fmt.Errorf("%w: %q", ErrUnknownMigration, name)
	}

	_, raw, err := loadMigrationsDoc(ctx, s)
	if err != nil {
		return fmt.Errorf("loading migrations doc: %w", err)
	}
	if raw == nil {
		raw = make(map[string]json.RawMessage)
	}

	now := time.Now().UTC()
	marker := &migrationMarker{
		CompletedAt: &now,
		Residuals:   residuals,
	}

	markerJSON, err := json.Marshal(marker)
	if err != nil {
		return fmt.Errorf("marshaling marker for %s: %w", name, err)
	}
	raw[string(name)] = markerJSON

	return persistMigrationsDoc(ctx, s, raw)
}

// ErrUnknownMigration is returned by MarkMigrationComplete when the caller
// passes an unrecognised MigrationName. This is a backstop for the typed
// constant; a typo should be caught at compile time.
var ErrUnknownMigration = errors.New("unknown migration name")

// isKnownMigration returns true if name is a recognised MigrationName.
func isKnownMigration(name MigrationName) bool {
	switch name {
	case MigrationDMKey, MigrationBackfill, MigrationGroupRefRepair, MigrationWorkspaceModeLabel,
		MigrationBrokerOwnershipBackfill, MigrationNonAgentDispatchStateBackfill,
		MigrationBrokerQuotaBindingsToSettings, MigrationEmptyPerAgentLegacyReport,
		MigrationUTCTimestampRepair, MigrationRunIntentBackfill,
		MigrationSAAssignmentLegacyBackfill, MigrationUserSecretAttributionRepair,
		MigrationTriggerInstallationAgentRoleBackfill, MigrationAppliedConfigEnvCleanup,
		MigrationLegacyEmbeddedBrokerLinks:
		return true
	default:
		return false
	}
}

// loadMigrationsDoc reads the _migrations section from hub_settings and
// returns it as a raw key-value map. Unknown keys are preserved so that
// a newer binary's markers survive a read-modify-write cycle by an older
// binary.
//
// Returns (nil, nil, nil) if the section does not exist.
// Returns (nil, nil, nil) if the section exists but is not a JSON object —
// treating corruption as "not complete" (retry) is the safe direction.
func loadMigrationsDoc(ctx context.Context, s store.Store) (*store.HubSetting, map[string]json.RawMessage, error) {
	hs, err := s.GetHubSetting(ctx, migrationsSectionName)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading %s: %w", migrationsSectionName, err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(hs.Value, &raw); err != nil {
		// Not a JSON object: treat as absent (safe direction is retry).
		return nil, nil, nil
	}
	return hs, raw, nil
}

// persistMigrationsDoc marshals and upserts the _migrations section.
// Uses expectedRevision = -1 (unconditional upsert) for conflict safety.
func persistMigrationsDoc(ctx context.Context, s store.Store, raw map[string]json.RawMessage) error {
	docJSON, err := json.Marshal(raw)
	if err != nil {
		return fmt.Errorf("marshaling migrations doc: %w", err)
	}

	if _, err := s.UpsertHubSetting(ctx, migrationsSectionName, docJSON, "system", -1, "seeded"); err != nil {
		return fmt.Errorf("upserting %s: %w", migrationsSectionName, err)
	}
	return nil
}

// loadBackfillMarker reads the backfill marker from the _migrations doc.
// Returns a zero-value backfillMarker (not complete, no projects done) if
// the section is absent, malformed, or missing the backfill key — all of
// which mean "retry", the safe direction.
func loadBackfillMarker(ctx context.Context, s store.Store) (backfillMarker, error) {
	_, raw, err := loadMigrationsDoc(ctx, s)
	if err != nil {
		return backfillMarker{}, err
	}
	if raw == nil {
		return backfillMarker{}, nil
	}

	entry, ok := raw[string(MigrationBackfill)]
	if !ok {
		return backfillMarker{}, nil
	}

	var m backfillMarker
	if err := json.Unmarshal(entry, &m); err != nil {
		// Malformed entry: safe direction is retry.
		return backfillMarker{}, nil
	}
	return m, nil
}

// saveBackfillProgress persists the backfill marker (per-project progress)
// into the _migrations doc, preserving all sibling keys (M-2).
func saveBackfillProgress(ctx context.Context, s store.Store, m backfillMarker) error {
	_, raw, err := loadMigrationsDoc(ctx, s)
	if err != nil {
		return fmt.Errorf("loading migrations doc: %w", err)
	}
	if raw == nil {
		raw = make(map[string]json.RawMessage)
	}

	markerJSON, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("marshaling backfill marker: %w", err)
	}
	raw[string(MigrationBackfill)] = markerJSON

	return persistMigrationsDoc(ctx, s, raw)
}
