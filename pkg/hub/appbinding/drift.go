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

package appbinding

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// DefaultDriftCacheTTL is the 10-minute cache lifetime for on-demand app
	// drift checks (design-app.md §4.4).
	DefaultDriftCacheTTL = 10 * time.Minute

	// DefaultDriftBudget caps how long GET /api/v1/projects/{id}/app waits on
	// an upstream SCM ResolveRef call before failing open.
	DefaultDriftBudget = 2 * time.Second

	// DefaultDriftCacheMax bounds the in-memory drift cache size.
	DefaultDriftCacheMax = 512
)

// LatestInfo reports the latest upstream commit resolved for a bound SCM
// application's tracked ref (design-app.md §4.4).
type LatestInfo struct {
	Commit    string    `json:"commit"`
	CheckedAt time.Time `json:"checkedAt"`
}

type driftCacheKey struct {
	provider scm.Provider
	repo     string
	ref      string
	scope    string
}

type driftCacheEntry struct {
	commit    string
	etag      string
	checkedAt time.Time
	expiresAt time.Time
}

// DriftResolver resolves the SCM fetcher, canonical source, and scoped
// credential for an app binding's source URL and tracked ref.
type DriftResolver func(ctx context.Context, sourceURL, ref string) (scmfetch.Fetcher, scmfetch.Source, scmfetch.Credential, error)

// DriftChecker caches on-demand scmfetch.ResolveRef lookups for bound Scion
// Applications. Its zero value is ready for use and never writes store rows.
type DriftChecker struct {
	mu      sync.Mutex
	entries map[driftCacheKey]driftCacheEntry

	// Optional test seams; zero values select defaults.
	Now    func() time.Time
	TTL    time.Duration
	Budget time.Duration
}

func (c *DriftChecker) clock() time.Time {
	c.mu.Lock()
	fn := c.Now
	c.mu.Unlock()
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}

func (c *DriftChecker) ttl() time.Duration {
	c.mu.Lock()
	d := c.TTL
	c.mu.Unlock()
	if d > 0 {
		return d
	}
	return DefaultDriftCacheTTL
}

func (c *DriftChecker) budget() time.Duration {
	c.mu.Lock()
	d := c.Budget
	c.mu.Unlock()
	if d > 0 {
		return d
	}
	return DefaultDriftBudget
}

func (c *DriftChecker) get(key driftCacheKey, now time.Time) (driftCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		return driftCacheEntry{}, false
	}
	entry, ok := c.entries[key]
	if !ok {
		return driftCacheEntry{}, false
	}
	if !now.Before(entry.expiresAt) {
		delete(c.entries, key)
		return driftCacheEntry{}, false
	}
	return entry, true
}

func (c *DriftChecker) put(key driftCacheKey, entry driftCacheEntry, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[driftCacheKey]driftCacheEntry)
	}
	if len(c.entries) >= DefaultDriftCacheMax {
		for k, v := range c.entries {
			if !now.Before(v.expiresAt) {
				delete(c.entries, k)
			}
		}
	}
	if len(c.entries) >= DefaultDriftCacheMax {
		var oldestKey driftCacheKey
		var oldestTime time.Time
		first := true
		for k, v := range c.entries {
			if first || v.checkedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.checkedAt
				first = false
			}
		}
		if !first {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = entry
}

// Check resolves the latest commit on binding's tracked ref using resolve and
// caches the result (along with the ETag) for DefaultDriftCacheTTL. It fails
// open (returning nil) on non-SCM bindings, errors, or timeouts, and never
// mutates store state.
func (c *DriftChecker) Check(ctx context.Context, binding *store.ProjectAppBinding, resolve DriftResolver) *LatestInfo {
	if binding == nil || binding.SourceKind != store.AppSourceKindSCM {
		return nil
	}
	sourceURL := strings.TrimSpace(binding.SourceURL)
	if sourceURL == "" {
		return nil
	}
	now := c.clock()
	ref := strings.TrimSpace(binding.Ref)
	if ref != "" && scmfetch.IsFullCommitSHA(ref) {
		commit := binding.Commit
		if commit == "" {
			commit = ref
		}
		return &LatestInfo{
			Commit:    commit,
			CheckedAt: now,
		}
	}
	if resolve == nil {
		return nil
	}

	checkCtx, cancel := context.WithTimeout(ctx, c.budget())
	defer cancel()

	fetcher, src, cred, err := resolve(checkCtx, sourceURL, ref)
	if err != nil || fetcher == nil {
		return nil
	}
	if ref != "" {
		src.Ref = ref
		src.RefAmbiguous = nil
	}

	key := driftCacheKey{
		provider: src.Repo.Provider,
		repo:     src.Repo.Canonical(),
		ref:      src.Ref,
		scope:    cred.EffectiveScope(),
	}
	if cached, ok := c.get(key, now); ok {
		return &LatestInfo{
			Commit:    cached.commit,
			CheckedAt: cached.checkedAt,
		}
	}

	resolved, _, err := fetcher.ResolveRef(checkCtx, src, cred)
	if err != nil || strings.TrimSpace(resolved.CommitSHA) == "" {
		return nil
	}

	checkedAt := c.clock()
	c.put(key, driftCacheEntry{
		commit:    resolved.CommitSHA,
		etag:      resolved.ETag,
		checkedAt: checkedAt,
		expiresAt: checkedAt.Add(c.ttl()),
	}, checkedAt)

	return &LatestInfo{
		Commit:    resolved.CommitSHA,
		CheckedAt: checkedAt,
	}
}
