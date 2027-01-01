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

package brokerownership

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const flatLinkMigrateCursorBinding = "brokerownership.flat_link_migrate"

// FlatLinkSkipReason explains why MigrateLegacyEmbeddedLinks performed no
// provider link writes.
type FlatLinkSkipReason string

const (
	FlatLinkSkipNone                   FlatLinkSkipReason = ""
	FlatLinkSkipTargetInvalid          FlatLinkSkipReason = "target_not_embedded_flat"
	FlatLinkSkipCloudRunTargetExcluded FlatLinkSkipReason = "cloudrun_target_excluded"
	FlatLinkSkipNoLegacyEmbeddedBroker FlatLinkSkipReason = "no_legacy_embedded_broker"
)

// FlatLinkMigrationResult summarizes one run of MigrateLegacyEmbeddedLinks.
type FlatLinkMigrationResult struct {
	TargetBrokerID     string
	LegacyBrokerIDs    []string
	Migrated           int
	AlreadyLinked      int
	DefaultsUpdated    int
	RetiredBrokers     int
	RetiredProviders   int
	MigratedProjectIDs []string
	SkippedReason      FlatLinkSkipReason
}

// isCloudRunTargetType reports whether targetType is a Cloud Run runtime target
// (case-insensitive, trimmed). Co-located flat Cloud Run brokers do not share
// the Hub's host metadata identity (hostIdentityIsHubOwn is false), so linking
// one with CreatedBy == "" would silently grant GCP Identity Passthrough
// provider_grant consent. Automatic link migration therefore excludes them.
func isCloudRunTargetType(targetType string) bool {
	return strings.EqualFold(strings.TrimSpace(targetType), "cloudrun")
}

// IsEligibleFlatLinkTarget reports whether broker is an eligible destination
// for automatic legacy-to-flat embedded broker project link migration.
//
// Eligible targets are strictly Hub-managed (CreatedBy == ""), co-located
// embedded (LabelBrokerRole == BrokerRoleEmbedded), flat (IsFlat()),
// non-Cloud-Run Runtime Brokers.
func IsEligibleFlatLinkTarget(broker *store.RuntimeBroker) (bool, FlatLinkSkipReason) {
	if broker == nil || !broker.IsFlat() || broker.RuntimeTarget == nil {
		return false, FlatLinkSkipTargetInvalid
	}
	if broker.CreatedBy != "" {
		return false, FlatLinkSkipTargetInvalid
	}
	if broker.Labels[LabelBrokerRole] != BrokerRoleEmbedded {
		return false, FlatLinkSkipTargetInvalid
	}
	if isCloudRunTargetType(broker.RuntimeTarget.Type) {
		return false, FlatLinkSkipCloudRunTargetExcluded
	}
	return true, FlatLinkSkipNone
}

// IsLegacyEmbeddedBroker reports whether broker is a retired Hub-managed
// legacy (non-flat) embedded Runtime Broker.
func IsLegacyEmbeddedBroker(broker *store.RuntimeBroker) bool {
	if broker == nil || broker.IsFlat() {
		return false
	}
	if broker.CreatedBy != "" {
		return false
	}
	return broker.Labels[LabelBrokerRole] == BrokerRoleEmbedded
}

// MigrateLegacyEmbeddedLinks carries project provider links (and matching
// per-project DefaultRuntimeBrokerID references) from retired Hub-managed
// legacy embedded Runtime Broker row(s) to targetBrokerID, which must be an
// eligible Hub-managed embedded flat Runtime Broker.
//
// Invariants:
//   - Scopes strictly to Hub-managed embedded brokers (CreatedBy == "" and
//     LabelBrokerRole == BrokerRoleEmbedded); never matches by broker name and
//     never touches remote/external or user-owned brokers.
//   - Preserves per-project isolation: only projects already linked to a
//     retired legacy embedded broker receive a link to targetBrokerID.
//   - Never silently grants GCP Identity Passthrough provider_grant consent:
//     flat Cloud Run targets are excluded and migrated links always record an
//     empty LinkedBy (never "auto-provide" and never a user/admin ID).
//   - Idempotent and safe on fresh installs (no-op when no legacy embedded
//     broker exists) and repeat runs (existing links are preserved).
func MigrateLegacyEmbeddedLinks(ctx context.Context, s store.Store, targetBrokerID string) (*FlatLinkMigrationResult, error) {
	res := &FlatLinkMigrationResult{TargetBrokerID: targetBrokerID}
	if s == nil {
		return nil, errors.New("migrate legacy embedded broker links: nil store")
	}
	targetBrokerID = strings.TrimSpace(targetBrokerID)
	if targetBrokerID == "" {
		res.SkippedReason = FlatLinkSkipTargetInvalid
		return res, nil
	}

	target, err := s.GetRuntimeBroker(ctx, targetBrokerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			res.SkippedReason = FlatLinkSkipTargetInvalid
			return res, nil
		}
		return nil, fmt.Errorf("migrate legacy embedded broker links: reading target broker %s: %w", targetBrokerID, err)
	}
	if ok, reason := IsEligibleFlatLinkTarget(target); !ok {
		res.SkippedReason = reason
		return res, nil
	}

	legacyBrokers, err := listLegacyEmbeddedBrokers(ctx, s, target.ID)
	if err != nil {
		return nil, err
	}
	if len(legacyBrokers) == 0 {
		res.SkippedReason = FlatLinkSkipNoLegacyEmbeddedBroker
		return res, nil
	}

	sort.Slice(legacyBrokers, func(i, j int) bool {
		return legacyBrokers[i].ID < legacyBrokers[j].ID
	})

	for _, legacy := range legacyBrokers {
		res.LegacyBrokerIDs = append(res.LegacyBrokerIDs, legacy.ID)
		providers, err := s.GetBrokerProjects(ctx, legacy.ID)
		if err != nil {
			return nil, fmt.Errorf("migrate legacy embedded broker links: listing projects for legacy broker %s: %w", legacy.ID, err)
		}
		sort.Slice(providers, func(i, j int) bool {
			return providers[i].ProjectID < providers[j].ProjectID
		})
		for _, legacyProv := range providers {
			existing, err := s.GetProjectProvider(ctx, legacyProv.ProjectID, target.ID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, fmt.Errorf("migrate legacy embedded broker links: checking provider (%s, %s): %w", legacyProv.ProjectID, target.ID, err)
			}
			if existing != nil {
				res.AlreadyLinked++
			} else {
				newProv := &store.ProjectProvider{
					ProjectID:  legacyProv.ProjectID,
					BrokerID:   target.ID,
					BrokerName: target.Name,
					LocalPath:  legacyProv.LocalPath,
					Status:     target.Status,
					LastSeen:   target.LastHeartbeat,
					LinkedBy:   "",
				}
				if addErr := s.AddProjectProvider(ctx, newProv); addErr != nil {
					if errors.Is(addErr, store.ErrAlreadyExists) {
						res.AlreadyLinked++
					} else {
						return nil, fmt.Errorf("migrate legacy embedded broker links: adding provider (%s, %s): %w", legacyProv.ProjectID, target.ID, addErr)
					}
				} else {
					res.Migrated++
					res.MigratedProjectIDs = append(res.MigratedProjectIDs, legacyProv.ProjectID)
				}
			}

			proj, err := s.GetProject(ctx, legacyProv.ProjectID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					continue
				}
				return nil, fmt.Errorf("migrate legacy embedded broker links: reading project %s: %w", legacyProv.ProjectID, err)
			}
			if proj.DefaultRuntimeBrokerID == legacy.ID {
				proj.DefaultRuntimeBrokerID = target.ID
				if uerr := s.UpdateProject(ctx, proj); uerr != nil {
					return nil, fmt.Errorf("migrate legacy embedded broker links: updating default broker for project %s: %w", proj.ID, uerr)
				}
				res.DefaultsUpdated++
			}
		}

		retiredBroker, retiredProvs, err := retireLegacyEmbeddedBroker(ctx, s, &legacy, providers)
		if err != nil {
			return nil, err
		}
		if retiredBroker {
			res.RetiredBrokers++
		}
		res.RetiredProviders += retiredProvs
	}

	return res, nil
}

// RetireLegacyEmbeddedBrokers marks every Hub-managed legacy (non-flat)
// embedded Runtime Broker row offline, clears its connection affinity and
// AutoProvide flag, and marks its project provider rows offline. It is
// idempotent and performs no writes when all legacy embedded brokers are
// already retired.
func RetireLegacyEmbeddedBrokers(ctx context.Context, s store.Store) (retiredBrokers int, retiredProviders int, err error) {
	if s == nil {
		return 0, 0, errors.New("retire legacy embedded brokers: nil store")
	}
	legacyBrokers, err := listLegacyEmbeddedBrokers(ctx, s, "")
	if err != nil {
		return 0, 0, err
	}
	sort.Slice(legacyBrokers, func(i, j int) bool {
		return legacyBrokers[i].ID < legacyBrokers[j].ID
	})
	for i := range legacyBrokers {
		legacy := &legacyBrokers[i]
		providers, err := s.GetBrokerProjects(ctx, legacy.ID)
		if err != nil {
			return retiredBrokers, retiredProviders, fmt.Errorf("retire legacy embedded brokers: listing projects for legacy broker %s: %w", legacy.ID, err)
		}
		rb, rp, err := retireLegacyEmbeddedBroker(ctx, s, legacy, providers)
		if err != nil {
			return retiredBrokers, retiredProviders, err
		}
		if rb {
			retiredBrokers++
		}
		retiredProviders += rp
	}
	return retiredBrokers, retiredProviders, nil
}

func retireLegacyEmbeddedBroker(ctx context.Context, s store.Store, legacy *store.RuntimeBroker, providers []store.ProjectProvider) (retiredBroker bool, retiredProviders int, err error) {
	for _, prov := range providers {
		if prov.Status == store.BrokerStatusOffline {
			continue
		}
		if err := s.UpdateProviderStatus(ctx, prov.ProjectID, legacy.ID, store.BrokerStatusOffline); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return false, retiredProviders, fmt.Errorf("retire legacy embedded broker %s: marking provider (%s, %s) offline: %w", legacy.ID, prov.ProjectID, legacy.ID, err)
		}
		retiredProviders++
	}
	needsBrokerUpdate := legacy.Status != store.BrokerStatusOffline ||
		legacy.ConnectionState != "disconnected" ||
		legacy.AutoProvide ||
		legacy.ConnectedHubID != nil ||
		legacy.ConnectedSessionID != nil ||
		legacy.ConnectedAt != nil
	if !needsBrokerUpdate {
		return false, retiredProviders, nil
	}
	legacy.Status = store.BrokerStatusOffline
	legacy.ConnectionState = "disconnected"
	legacy.AutoProvide = false
	legacy.ConnectedHubID = nil
	legacy.ConnectedSessionID = nil
	legacy.ConnectedAt = nil
	if err := s.UpdateRuntimeBroker(ctx, legacy); err != nil {
		return false, retiredProviders, fmt.Errorf("retire legacy embedded broker %s: updating broker row: %w", legacy.ID, err)
	}
	return true, retiredProviders, nil
}

func listLegacyEmbeddedBrokers(ctx context.Context, s store.Store, excludeID string) ([]store.RuntimeBroker, error) {
	var legacy []store.RuntimeBroker
	cursor := ""
	seen := make(map[string]struct{})
	for {
		page, err := s.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{}, store.ListOptions{
			Limit:          defaultPageSize,
			Cursor:         cursor,
			CursorBinding:  flatLinkMigrateCursorBinding,
			SkipTotalCount: true,
		})
		if err != nil {
			return nil, fmt.Errorf("migrate legacy embedded broker links: listing runtime brokers: %w", err)
		}
		for _, b := range page.Items {
			if b.ID == excludeID {
				continue
			}
			if IsLegacyEmbeddedBroker(&b) {
				legacy = append(legacy, b)
			}
		}
		if page.NextCursor == "" {
			return legacy, nil
		}
		if _, dup := seen[page.NextCursor]; dup {
			return nil, fmt.Errorf("migrate legacy embedded broker links: pagination returned repeated cursor %q", page.NextCursor)
		}
		seen[page.NextCursor] = struct{}{}
		cursor = page.NextCursor
	}
}
