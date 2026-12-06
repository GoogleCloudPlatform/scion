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
	"fmt"
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// runAppliedConfigEnvCleanup runs the one-shot, marker-tracked boot migration
// that adopts legacy TZ env values into ExplicitTimezone and strips
// leaked/secret/non-allowlisted env keys from agent AppliedConfig and terminal
// reincarnation snapshots (ptone/scion#11174).
//
// Must be invoked after SecretBackend initialization (inside initHubServer,
// before HTTP traffic is served) because secret-name matching requires a
// non-nil SecretBackend. Reuses store.LockDataMigrations so all _migrations
// marker writers remain serialized across HA Postgres replicas.
//
// Non-fatal startup semantics: a store error, missing secret backend,
// recovered panic, or any retryable per-row failure / conflict / non-terminal
// reincarnation logs at WARN/ERROR, leaves the completion marker unwritten so
// the next boot retries, and never blocks hub startup.
func runAppliedConfigEnvCleanup(ctx context.Context, s store.Store, srv *hub.Server) {
	runWithAdvisoryLock(ctx, s, store.LockDataMigrations, "applied config env cleanup", func() {
		defer func() {
			if r := recover(); r != nil {
				slog.ErrorContext(ctx, "Applied config env cleanup: recovered from panic; will retry next boot",
					"panic_type", fmt.Sprintf("%T", r))
			}
		}()

		done, err := IsMigrationComplete(ctx, s, MigrationAppliedConfigEnvCleanup)
		if err != nil {
			slog.ErrorContext(ctx, "Applied config env cleanup: failed to check completion marker; will attempt migration",
				"error", err)
		} else if done {
			slog.DebugContext(ctx, "Applied config env cleanup: already complete, skipping")
			return
		}

		if srv == nil || srv.GetSecretBackend() == nil {
			slog.WarnContext(ctx, "Applied config env cleanup: secret backend not initialized; skipping and will retry next boot")
			return
		}

		res, err := hub.RunAppliedConfigEnvCleanup(ctx, s, srv.GetSecretBackend())
		for _, a := range res.StrippedAgents {
			attrs := []any{"agent_id", a.AgentID}
			if a.TZAdopted {
				attrs = append(attrs, "tz_adopted", true)
			}
			if len(a.AppliedKeys) > 0 {
				attrs = append(attrs, "applied_config_env_keys", a.AppliedKeys)
			}
			if len(a.InlineKeys) > 0 {
				attrs = append(attrs, "inline_config_env_keys", a.InlineKeys)
			}
			if len(a.CreateInputsKeys) > 0 {
				attrs = append(attrs, "create_inputs_inline_config_env_keys", a.CreateInputsKeys)
			}
			slog.InfoContext(ctx, "Applied config env cleanup: normalized agent config", attrs...)
		}
		for _, rec := range res.StrippedReincarnations {
			attrs := []any{
				"reincarnation_id", rec.ReincarnationID,
				"agent_id", rec.AgentID,
				"snapshot", rec.Snapshot,
			}
			if len(rec.AppliedKeys) > 0 {
				attrs = append(attrs, "applied_config_env_keys", rec.AppliedKeys)
			}
			if len(rec.InlineKeys) > 0 {
				attrs = append(attrs, "inline_config_env_keys", rec.InlineKeys)
			}
			if len(rec.CreateInputsKeys) > 0 {
				attrs = append(attrs, "create_inputs_inline_config_env_keys", rec.CreateInputsKeys)
			}
			slog.InfoContext(ctx, "Applied config env cleanup: normalized reincarnation snapshot", attrs...)
		}

		if err != nil {
			slog.ErrorContext(ctx, "Applied config env cleanup: pass did not complete; will retry next boot",
				"agents_scanned", res.AgentsScanned,
				"agents_updated", res.AgentsUpdated,
				"agents_tz_adopted", res.AgentsTZAdopted,
				"agents_failed", res.AgentsFailed,
				"keys_stripped", res.KeysStripped,
				"reincarnations_scanned", res.ReincarnationsScanned,
				"reincarnations_updated", res.ReincarnationsUpdated,
				"reincarnations_failed", res.ReincarnationsFailed,
				"reincarnations_conflicted", res.ReincarnationsConflicted,
				"reincarnations_skipped_non_terminal", res.ReincarnationsSkippedNonTerminal,
				"reincarnation_keys_stripped", res.ReincarnationKeysStripped,
				"error", err)
			return
		}

		slog.InfoContext(ctx, "Applied config env cleanup: pass completed",
			"agents_scanned", res.AgentsScanned,
			"agents_updated", res.AgentsUpdated,
			"agents_tz_adopted", res.AgentsTZAdopted,
			"agents_failed", res.AgentsFailed,
			"keys_stripped", res.KeysStripped,
			"reincarnations_scanned", res.ReincarnationsScanned,
			"reincarnations_updated", res.ReincarnationsUpdated,
			"reincarnations_failed", res.ReincarnationsFailed,
			"reincarnations_conflicted", res.ReincarnationsConflicted,
			"reincarnations_skipped_non_terminal", res.ReincarnationsSkippedNonTerminal,
			"reincarnation_keys_stripped", res.ReincarnationKeysStripped)

		if res.HasRetryableIssues() {
			slog.WarnContext(ctx, "Applied config env cleanup: incomplete due to retryable failures or non-terminal reincarnations; marker not written, will retry next boot",
				"agents_failed", res.AgentsFailed,
				"reincarnations_failed", res.ReincarnationsFailed,
				"reincarnations_conflicted", res.ReincarnationsConflicted,
				"reincarnations_skipped_non_terminal", res.ReincarnationsSkippedNonTerminal)
			return
		}

		if markErr := MarkMigrationComplete(ctx, s, MigrationAppliedConfigEnvCleanup, 0); markErr != nil {
			slog.ErrorContext(ctx, "Applied config env cleanup: failed to write completion marker; will retry next boot",
				"error", markErr)
		}
	})
}
