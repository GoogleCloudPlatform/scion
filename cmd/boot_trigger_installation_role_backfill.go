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

// runTriggerInstallationRoleBackfill runs the one-time, audited startup
// backfill that populates agentRole + agentRoleSource ("installation_default")
// on pre-existing installation-token dispatch_agent triggers whose agentRole
// was empty (ptone/scion#9837 §4.1).
//
// Non-fatal startup semantics: a store error or recovered panic logs at ERROR,
// leaves the completion marker unset so the next startup retries, and never
// crashes the hub (the fire-time installation-ladder fallback remains active as
// a safety net). Per-trigger skips (e.g. concurrent revision conflicts) are
// counted as residuals and do not block the marker (M-1').
func runTriggerInstallationRoleBackfill(ctx context.Context, s store.Store, srv *hub.Server) {
	runWithAdvisoryLock(ctx, s, store.LockDataMigrations, "trigger installation agentRole backfill", func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("Trigger installation agentRole backfill: recovered from panic; will retry next boot",
					"panic_type", fmt.Sprintf("%T", r))
			}
		}()

		done, err := IsMigrationComplete(ctx, s, MigrationTriggerInstallationAgentRoleBackfill)
		if err != nil {
			slog.Error("Trigger installation agentRole backfill: failed to check completion marker; will attempt migration",
				"error", err)
		} else if done {
			slog.Debug("Trigger installation agentRole backfill: already complete, skipping")
			return
		}

		res, err := srv.BackfillInstallationTriggerAgentRoles(ctx)
		if err != nil {
			slog.Error("Trigger installation agentRole backfill: pass did not complete; will retry next boot",
				"examined", res.Examined, "updated", len(res.Updated), "skipped", len(res.Skipped), "error", err)
			return
		}
		slog.Info("Trigger installation agentRole backfill: pass completed",
			"examined", res.Examined, "updated", len(res.Updated), "skipped", len(res.Skipped))

		if markErr := MarkMigrationComplete(ctx, s, MigrationTriggerInstallationAgentRoleBackfill, len(res.Skipped)); markErr != nil {
			slog.Error("Trigger installation agentRole backfill: failed to write completion marker; will retry next boot",
				"error", markErr)
		}
	})
}
