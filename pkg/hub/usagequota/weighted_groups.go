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

package usagequota

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const defaultWeightedGroupCacheTTL = 60 * time.Second

type weightedGroupCacheEntry struct {
	groupIDs  []string
	expiresAt time.Time
}

// WeightedGroupResolver resolves the set of active weighted operational-quota
// pooled user groups (llm_units_per_group_*) for billing users at ingest and
// admission time.
//
// It is intentionally independent of the legacy raw-token / USD
// PooledGroupResolver and legacy group budget seeder so weighted-only team
// pools never leak into legacy seeding and vice versa.
//
// Effective nested memberships are computed via
// store.GetEffectiveGroupsForUsers (batched, recursive, deduplicated, sorted)
// and intersected with explicit user groups holding at least one positive
// (Value > 0) weighted pooled group limit binding at any scope (system or
// project).
type WeightedGroupResolver struct {
	storeFn func() store.Store
	ttl     time.Duration
	nowFn   func() time.Time

	mu              sync.RWMutex
	generation      uint64
	activeLoaded    bool
	activeExpiresAt time.Time
	activeGroupSet  map[string]struct{}
	userCache       map[string]weightedGroupCacheEntry

	resolveErrors        atomic.Int64
	resolveErrorsOnce    sync.Once
	resolveErrorsCounter metric.Int64Counter
}

// NewWeightedGroupResolver constructs a WeightedGroupResolver with the default
// 60s per-replica TTL cache.
func NewWeightedGroupResolver(st store.Store) *WeightedGroupResolver {
	return NewWeightedGroupResolverFunc(func() store.Store { return st })
}

// NewWeightedGroupResolverFunc constructs a WeightedGroupResolver backed by a
// live store getter so fault-injected or dynamically replaced stores are seen.
func NewWeightedGroupResolverFunc(storeFn func() store.Store) *WeightedGroupResolver {
	return &WeightedGroupResolver{
		storeFn:   storeFn,
		ttl:       defaultWeightedGroupCacheTTL,
		nowFn:     func() time.Time { return time.Now().UTC() },
		userCache: make(map[string]weightedGroupCacheEntry),
	}
}

func (r *WeightedGroupResolver) getStore() store.Store {
	if r == nil || r.storeFn == nil {
		return nil
	}
	return r.storeFn()
}

// SetNowFunc overrides the resolver's clock (used by tests).
func (r *WeightedGroupResolver) SetNowFunc(fn func() time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.nowFn = fn
	r.mu.Unlock()
}

// SetTTL overrides the resolver's cache TTL (used by tests).
func (r *WeightedGroupResolver) SetTTL(ttl time.Duration) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.ttl = ttl
	r.mu.Unlock()
}

// RecordResolveError increments the observable weighted-group resolution error
// counter (atomic + OTel metric) whenever ingest-time resolution fails.
func (r *WeightedGroupResolver) RecordResolveError(ctx context.Context) {
	if r == nil {
		return
	}
	r.resolveErrors.Add(1)
	r.resolveErrorsOnce.Do(func() {
		c, err := otel.GetMeterProvider().
			Meter("github.com/GoogleCloudPlatform/scion/pkg/hub/usagequota").
			Int64Counter(
				"scion.hub.usage.weighted_group_resolve_errors",
				metric.WithDescription("Count of weighted-group resolution failures during usage ingest"),
				metric.WithUnit("{error}"),
			)
		if err == nil {
			r.resolveErrorsCounter = c
		}
	})
	if r.resolveErrorsCounter != nil {
		r.resolveErrorsCounter.Add(ctx, 1)
	}
}

// ResolveErrorCount returns the number of ingest-time weighted-group
// resolution errors recorded on this replica.
func (r *WeightedGroupResolver) ResolveErrorCount() int64 {
	if r == nil {
		return 0
	}
	return r.resolveErrors.Load()
}

func (r *WeightedGroupResolver) now() time.Time {
	r.mu.RLock()
	fn := r.nowFn
	r.mu.RUnlock()
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}

// InvalidateAll clears both the active weighted-pool group set and all
// per-user cache entries on this replica.
func (r *WeightedGroupResolver) InvalidateAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.generation++
	r.activeLoaded = false
	r.activeExpiresAt = time.Time{}
	r.activeGroupSet = nil
	r.userCache = make(map[string]weightedGroupCacheEntry)
	r.mu.Unlock()
}

// InvalidateUser evicts a single user's cached effective weighted groups on
// this replica.
func (r *WeightedGroupResolver) InvalidateUser(userID string) {
	if r == nil || userID == "" {
		return
	}
	r.mu.Lock()
	delete(r.userCache, userID)
	r.mu.Unlock()
}

func (r *WeightedGroupResolver) activeWeightedGroups(ctx context.Context) (map[string]struct{}, time.Time, uint64, error) {
	now := r.now()

	r.mu.RLock()
	gen := r.generation
	if r.activeLoaded && now.Before(r.activeExpiresAt) {
		set := r.activeGroupSet
		exp := r.activeExpiresAt
		r.mu.RUnlock()
		return set, exp, gen, nil
	}
	ttl := r.ttl
	r.mu.RUnlock()

	st := r.getStore()
	if st == nil {
		return map[string]struct{}{}, now.Add(ttl), gen, nil
	}

	limitNames := store.WeightedPooledGroupBudgetLimitNames()
	candidateIDs := make(map[string]struct{})
	for _, name := range limitNames {
		def, err := st.GetLimitDefinitionByName(ctx, name)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			return nil, time.Time{}, 0, fmt.Errorf("lookup weighted limit definition %q: %w", name, err)
		}
		if def == nil {
			continue
		}
		bindings, err := st.ListEntitlementBindings(ctx, def.ID)
		if err != nil {
			return nil, time.Time{}, 0, fmt.Errorf("list weighted entitlement bindings for %q: %w", name, err)
		}
		for _, b := range bindings {
			if b != nil && b.SubjectType == store.EntitlementSubjectGroup && b.SubjectID != "" && b.Value > 0 {
				candidateIDs[b.SubjectID] = struct{}{}
			}
		}
	}

	activeSet := make(map[string]struct{}, len(candidateIDs))
	if len(candidateIDs) > 0 {
		ids := make([]string, 0, len(candidateIDs))
		for id := range candidateIDs {
			ids = append(ids, id)
		}
		groups, err := st.GetGroupsByIDs(ctx, ids)
		if err != nil {
			return nil, time.Time{}, 0, fmt.Errorf("load weighted pooled groups: %w", err)
		}
		for i := range groups {
			if groups[i].GroupType == store.GroupTypeExplicit {
				activeSet[groups[i].ID] = struct{}{}
			}
		}
	}

	activeExp := now.Add(ttl)
	r.mu.Lock()
	if r.generation == gen {
		r.activeLoaded = true
		r.activeExpiresAt = activeExp
		r.activeGroupSet = activeSet
		// Clear per-user cache whenever the active set reloads so no user entry
		// can outlive the active set it was computed against.
		r.userCache = make(map[string]weightedGroupCacheEntry)
	}
	r.mu.Unlock()
	return activeSet, activeExp, gen, nil
}

// ResolveForUser returns the sorted, deduplicated list of active weighted
// pooled group IDs for a single billing user.
func (r *WeightedGroupResolver) ResolveForUser(ctx context.Context, userID string) ([]string, error) {
	if r == nil || r.getStore() == nil || userID == "" {
		return nil, nil
	}
	res, err := r.ResolveForUsers(ctx, []string{userID})
	if err != nil {
		return nil, err
	}
	return res[userID], nil
}

// ResolveForUsers resolves active weighted pooled group IDs for a batch of
// distinct billing users in one pass.
func (r *WeightedGroupResolver) ResolveForUsers(ctx context.Context, userIDs []string) (map[string][]string, error) {
	st := r.getStore()
	if r == nil || st == nil || len(userIDs) == 0 {
		return map[string][]string{}, nil
	}
	activeSet, activeExp, gen, err := r.activeWeightedGroups(ctx)
	if err != nil {
		return nil, err
	}
	if len(activeSet) == 0 {
		return map[string][]string{}, nil
	}

	now := r.now()
	result := make(map[string][]string, len(userIDs))
	seen := make(map[string]struct{}, len(userIDs))
	var misses []string

	r.mu.RLock()
	ttl := r.ttl
	for _, uid := range userIDs {
		if uid == "" {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		if entry, ok := r.userCache[uid]; ok && now.Before(entry.expiresAt) {
			if len(entry.groupIDs) > 0 {
				cp := make([]string, len(entry.groupIDs))
				copy(cp, entry.groupIDs)
				result[uid] = cp
			}
			continue
		}
		misses = append(misses, uid)
	}
	r.mu.RUnlock()

	if len(misses) == 0 {
		return result, nil
	}

	effByUser, err := st.GetEffectiveGroupsForUsers(ctx, misses)
	if err != nil {
		return nil, fmt.Errorf("resolve effective groups for weighted quotas: %w", err)
	}

	exp := now.Add(ttl)
	if !activeExp.IsZero() && activeExp.Before(exp) {
		exp = activeExp
	}
	computed := make(map[string][]string, len(misses))
	for _, uid := range misses {
		eff := effByUser[uid]
		var matched []string
		if len(eff) > 0 {
			seenG := make(map[string]struct{}, len(eff))
			for _, gid := range eff {
				if _, active := activeSet[gid]; !active {
					continue
				}
				if _, dup := seenG[gid]; dup {
					continue
				}
				seenG[gid] = struct{}{}
				matched = append(matched, gid)
			}
			sort.Strings(matched)
		}
		computed[uid] = matched
		if len(matched) > 0 {
			cp := make([]string, len(matched))
			copy(cp, matched)
			result[uid] = cp
		}
	}

	r.mu.Lock()
	if r.generation == gen {
		for uid, matched := range computed {
			r.userCache[uid] = weightedGroupCacheEntry{
				groupIDs:  matched,
				expiresAt: exp,
			}
		}
	}
	r.mu.Unlock()

	return result, nil
}
