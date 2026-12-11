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

package runtime

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// defaultTemplateGCInterval is how often the broker sweeps unused
	// Scion-managed ActorTemplates when V1SubstrateConfig.TemplateGCInterval
	// is unset.
	defaultTemplateGCInterval = time.Hour

	// defaultTemplateGCTTL is the minimum idle age (since creation, update, or
	// last observed use) before an unreferenced Scion-managed ActorTemplate is
	// evicted by TTL when V1SubstrateConfig.TemplateGCTTL is unset.
	defaultTemplateGCTTL = 24 * time.Hour
)

// Process-wide template activity tracking, shared across all SubstrateRuntime
// instances (matching substrateAgentStateMu's process-wide scope so multiple
// substrate profiles pointing at the same cluster coordinate safely):
//   - substrateTemplateInFlight refcounts templates currently between
//     ensureActorTemplate and CreateActor in an active Run; GC never deletes
//     any template with a positive count.
//   - substrateTemplateLastUsed records the latest time a template was used
//     by Run or observed referenced by a live actor/tag, so TTL and LRU
//     eviction measure idle time rather than creation time alone.
var (
	substrateTemplateUsageMu  sync.Mutex
	substrateTemplateInFlight = make(map[string]int)
	substrateTemplateLastUsed = make(map[string]time.Time)
)

func substrateTemplateKey(atespace, name string) string {
	return atespace + "/" + name
}

// acquireSubstrateTemplateUse pins atespace/name as in-flight and updates its
// last-used timestamp. The returned release func is idempotent (safe to invoke
// both explicitly after CreateActor and in a defer).
func acquireSubstrateTemplateUse(atespace, name string, now time.Time) func(time.Time) {
	key := substrateTemplateKey(atespace, name)
	substrateTemplateUsageMu.Lock()
	substrateTemplateInFlight[key]++
	if now.After(substrateTemplateLastUsed[key]) {
		substrateTemplateLastUsed[key] = now
	}
	substrateTemplateUsageMu.Unlock()

	var once sync.Once
	return func(doneAt time.Time) {
		once.Do(func() {
			substrateTemplateUsageMu.Lock()
			if n := substrateTemplateInFlight[key] - 1; n <= 0 {
				delete(substrateTemplateInFlight, key)
			} else {
				substrateTemplateInFlight[key] = n
			}
			if doneAt.After(substrateTemplateLastUsed[key]) {
				substrateTemplateLastUsed[key] = doneAt
			}
			substrateTemplateUsageMu.Unlock()
		})
	}
}

func isSubstrateTemplateInFlight(key string) bool {
	substrateTemplateUsageMu.Lock()
	n := substrateTemplateInFlight[key]
	substrateTemplateUsageMu.Unlock()
	return n > 0
}

func touchSubstrateTemplateLastUsed(key string, now time.Time) {
	substrateTemplateUsageMu.Lock()
	if now.After(substrateTemplateLastUsed[key]) {
		substrateTemplateLastUsed[key] = now
	}
	substrateTemplateUsageMu.Unlock()
}

func recordedSubstrateTemplateLastUsed(key string) time.Time {
	substrateTemplateUsageMu.Lock()
	t := substrateTemplateLastUsed[key]
	substrateTemplateUsageMu.Unlock()
	return t
}

func deleteSubstrateTemplateLastUsed(key string) {
	substrateTemplateUsageMu.Lock()
	delete(substrateTemplateLastUsed, key)
	substrateTemplateUsageMu.Unlock()
}

func pruneSubstrateTemplateLastUsed(present map[string]bool) {
	substrateTemplateUsageMu.Lock()
	for k := range substrateTemplateLastUsed {
		if !present[k] && substrateTemplateInFlight[k] == 0 {
			delete(substrateTemplateLastUsed, k)
		}
	}
	substrateTemplateUsageMu.Unlock()
}

// ResetSubstrateTemplateUsageForTest clears the process-wide template usage
// tracking maps and returns a restore func for t.Cleanup.
func ResetSubstrateTemplateUsageForTest() (restore func()) {
	substrateTemplateUsageMu.Lock()
	prevInFlight := substrateTemplateInFlight
	prevLastUsed := substrateTemplateLastUsed
	substrateTemplateInFlight = make(map[string]int)
	substrateTemplateLastUsed = make(map[string]time.Time)
	substrateTemplateUsageMu.Unlock()
	return func() {
		substrateTemplateUsageMu.Lock()
		substrateTemplateInFlight = prevInFlight
		substrateTemplateLastUsed = prevLastUsed
		substrateTemplateUsageMu.Unlock()
	}
}

// templateGCInterval resolves V1SubstrateConfig.TemplateGCInterval: empty
// returns defaultTemplateGCInterval; "0s" returns 0 (disabled).
func templateGCInterval(sc config.V1SubstrateConfig) time.Duration {
	if sc.TemplateGCInterval == "" {
		return defaultTemplateGCInterval
	}
	d, err := time.ParseDuration(sc.TemplateGCInterval)
	if err != nil || d < 0 {
		return defaultTemplateGCInterval
	}
	return d
}

// templateGCTTL resolves V1SubstrateConfig.TemplateGCTTL: empty returns
// defaultTemplateGCTTL; "0s" returns 0 (TTL eviction disabled).
func templateGCTTL(sc config.V1SubstrateConfig) time.Duration {
	if sc.TemplateGCTTL == "" {
		return defaultTemplateGCTTL
	}
	d, err := time.ParseDuration(sc.TemplateGCTTL)
	if err != nil || d < 0 {
		return defaultTemplateGCTTL
	}
	return d
}

// templateGCMaxCount resolves V1SubstrateConfig.TemplateGCMaxCount (0 means no
// per-atespace count cap).
func templateGCMaxCount(sc config.V1SubstrateConfig) int {
	if sc.TemplateGCMaxCount < 0 {
		return 0
	}
	return sc.TemplateGCMaxCount
}

// TemplateGCInterval implements TemplateGarbageCollector.
func (r *SubstrateRuntime) TemplateGCInterval() time.Duration {
	return templateGCInterval(r.cfg)
}

var _ TemplateGarbageCollector = (*SubstrateRuntime)(nil)

// CollectUnusedTemplates implements TemplateGarbageCollector
// (substrate-runtime.md §11): it lists all ActorTemplates, Actors, and Tags
// across the Substrate cluster, filters strictly to Scion-managed templates
// (atespace and template name both prefixed with "scion-"), skips every
// template referenced by any actor (active, suspended, crashed, or deleting),
// actor snapshot, external (non-golden) tag, in-flight launch, or in-progress
// golden build, and deletes remaining stale templates by TTL and/or per-
// atespace LRU cap.
//
// Fail-closed: if any of ListActorTemplates, ListActors, or ListTags fails, no
// template is deleted in this sweep. Each DeleteActorTemplate carries the
// template's UID as a DeleteOptions precondition so a concurrently replaced
// template is never deleted.
func (r *SubstrateRuntime) CollectUnusedTemplates(ctx context.Context) (TemplateGCResult, error) {
	var res TemplateGCResult

	ttl := templateGCTTL(r.cfg)
	maxCount := templateGCMaxCount(r.cfg)
	if ttl == 0 && maxCount == 0 {
		return res, nil
	}

	templates, err := r.listAllActorTemplates(ctx)
	if err != nil {
		return res, err
	}
	actors, err := r.listAllActorsForGC(ctx)
	if err != nil {
		return res, err
	}
	tags, err := r.listAllTags(ctx)
	if err != nil {
		return res, err
	}

	now := r.nowNow().UTC()
	readyTimeout := templateReadyTimeout(r.cfg)

	// Map each template's own golden tag ("<atespace>/<tagName>") to the
	// owning template's key and UID so we do not mistake a template's own
	// golden tag for an external tag reference (DeleteActorTemplate removes
	// the template together with its golden tag).
	type goldenOwner struct {
		key string
		uid string
	}
	goldenTagOwners := make(map[string]goldenOwner)
	presentScionKeys := make(map[string]bool)
	for _, tmpl := range templates {
		atespace := tmpl.GetMetadata().GetAtespace()
		name := tmpl.GetMetadata().GetName()
		key := substrateTemplateKey(atespace, name)
		if isScionManagedTemplate(atespace, name) {
			presentScionKeys[key] = true
		}
		if gt := tmpl.GetStatus().GetGoldenSnapshotStatus().GetGoldenTag(); gt != nil && gt.GetName() != "" {
			gtAtespace := gt.GetAtespace()
			if gtAtespace == "" {
				gtAtespace = atespace
			}
			goldenTagOwners[substrateTemplateKey(gtAtespace, gt.GetName())] = goldenOwner{
				key: key,
				uid: tmpl.GetMetadata().GetUid(),
			}
		}
	}

	referencedByRef := make(map[string]bool)
	referencedByUID := make(map[string]bool)

	// Every actor in any state (running, resuming, suspended, suspending,
	// crashed, reverting, deleting) protects its ActorTemplate, any template
	// referenced by its snapshots, and any template whose golden tag it was
	// seeded from.
	for _, actor := range actors {
		actorAtespace := actor.GetMetadata().GetAtespace()
		if ref := actor.GetActorTemplate(); ref != nil && ref.GetName() != "" {
			refAtespace := ref.GetAtespace()
			if refAtespace == "" {
				refAtespace = actorAtespace
			}
			referencedByRef[substrateTemplateKey(refAtespace, ref.GetName())] = true
		}
		for _, snap := range actor.GetStatus().GetSnapshots() {
			if uid := snap.GetActorTemplateUid(); uid != "" {
				referencedByUID[uid] = true
			}
		}
		if st := actor.GetSourceTag(); st != nil && st.GetName() != "" {
			stAtespace := st.GetAtespace()
			if stAtespace == "" {
				stAtespace = actorAtespace
			}
			if owner, ok := goldenTagOwners[substrateTemplateKey(stAtespace, st.GetName())]; ok {
				referencedByRef[owner.key] = true
				if owner.uid != "" {
					referencedByUID[owner.uid] = true
				}
			}
		}
	}

	// Every non-golden Tag protects the ActorTemplate UID recorded in its
	// status or snapshot. If a non-golden tag in a scion- atespace has neither
	// UID populated (e.g. partial state), fail closed for that atespace.
	atespaceHasUnknownTag := make(map[string]bool)
	for _, tag := range tags {
		tagAtespace := tag.GetMetadata().GetAtespace()
		tagName := tag.GetMetadata().GetName()
		tagKey := substrateTemplateKey(tagAtespace, tagName)
		tagUID := tag.GetStatus().GetActorTemplateUid()
		snapUID := tag.GetStatus().GetSnapshot().GetActorTemplateUid()

		if owner, isGolden := goldenTagOwners[tagKey]; isGolden {
			uidMatchesOwner := (tagUID == "" || owner.uid == "" || tagUID == owner.uid) &&
				(snapUID == "" || owner.uid == "" || snapUID == owner.uid)
			if uidMatchesOwner {
				continue
			}
		}

		if tagUID != "" {
			referencedByUID[tagUID] = true
		}
		if snapUID != "" {
			referencedByUID[snapUID] = true
		}
		if tagUID == "" && snapUID == "" && strings.HasPrefix(tagAtespace, substrateAtespacePrefix) {
			atespaceHasUnknownTag[tagAtespace] = true
		}
	}

	type gcCandidate struct {
		tmpl     *ateapipb.ActorTemplate
		atespace string
		name     string
		uid      string
		key      string
		lastUsed time.Time
		failed   bool
	}

	perAtespaceTotal := make(map[string]int)
	perAtespaceCandidates := make(map[string][]gcCandidate)

	for _, tmpl := range templates {
		atespace := tmpl.GetMetadata().GetAtespace()
		name := tmpl.GetMetadata().GetName()
		if !isScionManagedTemplate(atespace, name) {
			continue
		}
		res.Scanned++
		perAtespaceTotal[atespace]++

		uid := tmpl.GetMetadata().GetUid()
		key := substrateTemplateKey(atespace, name)

		if referencedByRef[key] || (uid != "" && referencedByUID[uid]) {
			touchSubstrateTemplateLastUsed(key, now)
			res.SkippedReferenced++
			continue
		}
		if atespaceHasUnknownTag[atespace] {
			res.SkippedReferenced++
			continue
		}
		if isSubstrateTemplateInFlight(key) {
			res.SkippedActive++
			continue
		}
		if tmpl.GetMetadata().GetDeleteTime() != nil {
			res.SkippedActive++
			continue
		}

		failed := templateErrorMessage(tmpl) != ""
		if !templateIsReady(tmpl) && !failed {
			// Golden snapshot build may still be running (possibly from
			// another broker replica). Protect it for at least readyTimeout.
			ct := templateCreateTime(tmpl)
			if ct.IsZero() || now.Sub(ct) < readyTimeout {
				res.SkippedActive++
				continue
			}
		}

		lastUsed := effectiveTemplateLastUsed(tmpl, key, now)
		perAtespaceCandidates[atespace] = append(perAtespaceCandidates[atespace], gcCandidate{
			tmpl:     tmpl,
			atespace: atespace,
			name:     name,
			uid:      uid,
			key:      key,
			lastUsed: lastUsed,
			failed:   failed,
		})
	}

	var toDelete []gcCandidate
	for atespace, cands := range perAtespaceCandidates {
		selected := make([]bool, len(cands))
		selectedCount := 0

		// Pass 1: evict failed unreferenced golden templates immediately and
		// any candidate whose idle age meets or exceeds TTL.
		for i, c := range cands {
			if c.failed || (ttl > 0 && !now.Before(c.lastUsed.Add(ttl))) {
				selected[i] = true
				selectedCount++
			}
		}

		// Pass 2: per-atespace LRU eviction when total remaining templates
		// exceed maxCount. Evict oldest effective lastUsed first (tie-broken
		// by template name for determinism).
		if maxCount > 0 {
			remainingTotal := perAtespaceTotal[atespace] - selectedCount
			if remainingTotal > maxCount {
				excess := remainingTotal - maxCount
				var remainingIdx []int
				for i := range cands {
					if !selected[i] {
						remainingIdx = append(remainingIdx, i)
					}
				}
				sort.Slice(remainingIdx, func(a, b int) bool {
					ca, cb := cands[remainingIdx[a]], cands[remainingIdx[b]]
					if !ca.lastUsed.Equal(cb.lastUsed) {
						return ca.lastUsed.Before(cb.lastUsed)
					}
					return ca.name < cb.name
				})
				for i := 0; i < excess && i < len(remainingIdx); i++ {
					selected[remainingIdx[i]] = true
					selectedCount++
				}
			}
		}

		for i, c := range cands {
			if selected[i] {
				toDelete = append(toDelete, c)
			} else {
				res.SkippedFresh++
			}
		}
	}

	// Delete in deterministic order so logs and tests are reproducible.
	sort.Slice(toDelete, func(i, j int) bool {
		if toDelete[i].atespace != toDelete[j].atespace {
			return toDelete[i].atespace < toDelete[j].atespace
		}
		return toDelete[i].name < toDelete[j].name
	})

	for _, c := range toDelete {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		// Re-check in-flight state right before deleting in case a local Run
		// acquired this template while the list calls were in progress.
		if isSubstrateTemplateInFlight(c.key) {
			res.SkippedActive++
			continue
		}
		_, err := r.client.DeleteActorTemplate(ctx, &ateapipb.DeleteActorTemplateRequest{
			ActorTemplate: &ateapipb.ObjectRef{Atespace: c.atespace, Name: c.name},
			Options:       deleteOptionsForUID(c.uid),
		})
		if err != nil {
			switch status.Code(err) {
			case codes.NotFound:
				deleteSubstrateTemplateLastUsed(c.key)
				delete(presentScionKeys, c.key)
				continue
			case codes.FailedPrecondition:
				// Concurrently referenced or replaced (e.g. another broker
				// replica created an actor on this template).
				touchSubstrateTemplateLastUsed(c.key, now)
				res.SkippedReferenced++
				continue
			default:
				res.Failed++
				runtimeLog().Warn("substrate: template GC failed to delete unused ActorTemplate",
					"atespace", c.atespace, "template", c.name, "uid", c.uid, "error", err)
				continue
			}
		}
		res.Deleted++
		deleteSubstrateTemplateLastUsed(c.key)
		delete(presentScionKeys, c.key)
	}

	pruneSubstrateTemplateLastUsed(presentScionKeys)
	return res, nil
}

func isScionManagedTemplate(atespace, name string) bool {
	return strings.HasPrefix(atespace, substrateAtespacePrefix) &&
		strings.HasPrefix(name, substrateTemplateNamePrefix)
}

func templateCreateTime(tmpl *ateapipb.ActorTemplate) time.Time {
	ts := tmpl.GetMetadata().GetCreateTime()
	if ts == nil || !ts.IsValid() {
		return time.Time{}
	}
	return ts.AsTime().UTC()
}

// effectiveTemplateLastUsed returns the most recent of create_time,
// update_time, and any process-local recorded usage. If no timestamp is
// available at all, it falls back to now so a template with missing server
// metadata is not prematurely evicted by TTL.
func effectiveTemplateLastUsed(tmpl *ateapipb.ActorTemplate, key string, now time.Time) time.Time {
	var best time.Time
	if ts := tmpl.GetMetadata().GetCreateTime(); ts != nil && ts.IsValid() {
		if t := ts.AsTime().UTC(); t.After(best) {
			best = t
		}
	}
	if ts := tmpl.GetMetadata().GetUpdateTime(); ts != nil && ts.IsValid() {
		if t := ts.AsTime().UTC(); t.After(best) {
			best = t
		}
	}
	if t := recordedSubstrateTemplateLastUsed(key); !t.IsZero() && t.After(best) {
		best = t
	}
	if best.IsZero() {
		return now
	}
	return best
}

func (r *SubstrateRuntime) listAllActorTemplates(ctx context.Context) ([]*ateapipb.ActorTemplate, error) {
	var out []*ateapipb.ActorTemplate
	pageToken := ""
	for page := 0; ; page++ {
		if page >= maxActorListPages {
			return nil, fmt.Errorf("substrate: list actor templates: exceeded %d pages", maxActorListPages)
		}
		resp, err := r.client.ListActorTemplates(ctx, &ateapipb.ListActorTemplatesRequest{
			Options: &ateapipb.ListOptions{PageSize: substrateListPageSize, PageToken: pageToken},
		})
		if err != nil {
			return nil, fmt.Errorf("substrate: list actor templates: %w", err)
		}
		out = append(out, resp.GetActorTemplates()...)
		next := resp.GetNextPageToken()
		if next != "" && next == pageToken {
			return nil, fmt.Errorf("substrate: list actor templates: server returned a repeated page token")
		}
		pageToken = next
		if pageToken == "" {
			break
		}
	}
	return out, nil
}

func (r *SubstrateRuntime) listAllActorsForGC(ctx context.Context) ([]*ateapipb.Actor, error) {
	var out []*ateapipb.Actor
	pageToken := ""
	for page := 0; ; page++ {
		if page >= maxActorListPages {
			return nil, fmt.Errorf("substrate: list actors for template GC: exceeded %d pages", maxActorListPages)
		}
		resp, err := r.client.ListActors(ctx, &ateapipb.ListActorsRequest{
			Options: &ateapipb.ListOptions{PageSize: substrateListPageSize, PageToken: pageToken},
		})
		if err != nil {
			return nil, fmt.Errorf("substrate: list actors for template GC: %w", err)
		}
		out = append(out, resp.GetActors()...)
		next := resp.GetNextPageToken()
		if next != "" && next == pageToken {
			return nil, fmt.Errorf("substrate: list actors for template GC: server returned a repeated page token")
		}
		pageToken = next
		if pageToken == "" {
			break
		}
	}
	return out, nil
}

func (r *SubstrateRuntime) listAllTags(ctx context.Context) ([]*ateapipb.Tag, error) {
	var out []*ateapipb.Tag
	pageToken := ""
	for page := 0; ; page++ {
		if page >= maxActorListPages {
			return nil, fmt.Errorf("substrate: list tags for template GC: exceeded %d pages", maxActorListPages)
		}
		resp, err := r.client.ListTags(ctx, &ateapipb.ListTagsRequest{
			Options: &ateapipb.ListOptions{PageSize: substrateListPageSize, PageToken: pageToken},
		})
		if err != nil {
			return nil, fmt.Errorf("substrate: list tags for template GC: %w", err)
		}
		out = append(out, resp.GetTags()...)
		next := resp.GetNextPageToken()
		if next != "" && next == pageToken {
			return nil, fmt.Errorf("substrate: list tags for template GC: server returned a repeated page token")
		}
		pageToken = next
		if pageToken == "" {
			break
		}
	}
	return out, nil
}
