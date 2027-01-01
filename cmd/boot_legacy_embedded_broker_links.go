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
	"errors"
	"log/slog"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/brokerownership"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// runLegacyEmbeddedBrokerLinksMigration carries existing project provider links
// from retired Hub-managed legacy embedded Runtime Broker row(s) to the newly
// activated co-located flat Runtime Broker when upgrading from a legacy
// co-located broker release to a flat-broker release (ptone/scion#12483).
//
// It runs at most once per Hub database (tracked by
// MigrationLegacyEmbeddedBrokerLinks) so that a subsequent explicit unlink by
// an admin or project owner is never undone on restart. It runs only when
// exactly one eligible Hub-host (non-Cloud-Run) co-located flat Runtime Broker
// is active so multi-instance hosts never guess which runtime existing projects
// should move to.
func runLegacyEmbeddedBrokerLinksMigration(ctx context.Context, s store.Store, activeBrokerIDs []string) {
	if s == nil || len(activeBrokerIDs) == 0 {
		return
	}

	done, err := IsMigrationComplete(ctx, s, MigrationLegacyEmbeddedBrokerLinks)
	if err != nil {
		slog.Error("Legacy embedded broker link migration: failed to check completion marker; will attempt migration",
			"error", err)
	} else if done {
		slog.Debug("Legacy embedded broker link migration: already complete, skipping link copy")
		if rb, rp, rerr := brokerownership.RetireLegacyEmbeddedBrokers(ctx, s); rerr != nil {
			slog.Warn("Legacy embedded broker retirement: failed to retire residual legacy embedded broker(s)",
				"error", rerr)
		} else if rb > 0 || rp > 0 {
			slog.Info("Legacy embedded broker retirement: retired residual online legacy embedded broker(s)",
				"retired_brokers", rb,
				"retired_providers", rp,
			)
		}
		return
	}

	seen := make(map[string]struct{}, len(activeBrokerIDs))
	eligible := make([]string, 0, len(activeBrokerIDs))
	for _, id := range activeBrokerIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		b, err := s.GetRuntimeBroker(ctx, id)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			slog.Error("Legacy embedded broker link migration: failed to read active flat broker; will retry next boot",
				"broker_id", id, "error", err)
			return
		}
		if ok, _ := brokerownership.IsEligibleFlatLinkTarget(b); ok {
			eligible = append(eligible, b.ID)
		}
	}

	if len(eligible) == 0 {
		slog.Debug("Legacy embedded broker link migration: no eligible Hub-host embedded flat Runtime Broker active, skipping")
		return
	}
	if len(eligible) > 1 {
		slog.Warn("Legacy embedded broker link migration: multiple eligible co-located flat Runtime Brokers active; skipping automatic migration to avoid ambiguous placement (link projects explicitly in Project Settings -> Brokers)",
			"eligible_count", len(eligible))
		return
	}

	res, err := brokerownership.MigrateLegacyEmbeddedLinks(ctx, s, eligible[0])
	if err != nil {
		slog.Error("Legacy embedded broker link migration: pass did not complete; will retry next boot",
			"target_broker_id", eligible[0], "error", err)
		return
	}

	if res.Migrated > 0 || res.DefaultsUpdated > 0 || res.RetiredBrokers > 0 || res.RetiredProviders > 0 {
		slog.Info("Legacy embedded broker link migration: migrated project provider links to embedded flat Runtime Broker",
			"target_broker_id", res.TargetBrokerID,
			"legacy_broker_count", len(res.LegacyBrokerIDs),
			"migrated_links", res.Migrated,
			"already_linked", res.AlreadyLinked,
			"defaults_updated", res.DefaultsUpdated,
			"retired_brokers", res.RetiredBrokers,
			"retired_providers", res.RetiredProviders,
		)
	} else {
		slog.Debug("Legacy embedded broker link migration: no project provider links to migrate",
			"target_broker_id", res.TargetBrokerID,
			"skipped_reason", string(res.SkippedReason),
		)
	}

	if markErr := MarkMigrationComplete(ctx, s, MigrationLegacyEmbeddedBrokerLinks, 0); markErr != nil {
		slog.Error("Legacy embedded broker link migration: failed to write completion marker",
			"error", markErr)
	}
}
