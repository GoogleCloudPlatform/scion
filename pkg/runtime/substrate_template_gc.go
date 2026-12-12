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
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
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

	// maxSubstrateTemplateLastUsed caps the process-wide last-used map so a
	// broker with template GC disabled cannot accumulate unbounded entries over
	// long uptimes with rotating image digests or resource shapes.
	maxSubstrateTemplateLastUsed = 4096
)

// Process-wide template activity tracking, scoped by normalized APIEndpoint so
// multiple profiles targeting the same Substrate cluster coordinate safely
// while distinct Substrate clusters never share pins or cross-prune each
// other's last-used timestamps:
//   - substrateTemplateInFlight refcounts templates currently between
//     ensureActorTemplate and CreateActor in an active Run; GC never deletes
//     any template with a positive count.
//   - substrateTemplateLastUsed records the latest time a template was used
//     by Run or observed referenced by a live actor/tag, so TTL and LRU
//     eviction measure idle time rather than creation time alone.
//   - substrateTemplateUseSeq is a monotonic per-key counter incremented on
//     both acquire and release so CollectUnusedTemplates detects any local Run
//     that acquired, created an actor, and released a warm template between
//     the pre-list snapshot and DeleteActorTemplate (even under coarse or
//     frozen clocks, or LRU eviction).
var (
	substrateTemplateUsageMu  sync.Mutex
	substrateTemplateInFlight = make(map[string]int)
	substrateTemplateLastUsed = make(map[string]time.Time)
	substrateTemplateUseSeq   = make(map[string]uint64)
)

func normalizeSubstrateAPIEndpoint(endpoint string) string {
	ep := strings.ToLower(strings.TrimSpace(endpoint))
	ep = strings.TrimPrefix(ep, "dns:///")
	return strings.TrimSpace(ep)
}

func substrateTemplateRefKey(atespace, name string) string {
	return atespace + "/" + name
}

func substrateTemplateUsageKey(apiEndpoint, atespace, name string) string {
	return normalizeSubstrateAPIEndpoint(apiEndpoint) + "|" + atespace + "/" + name
}

func recordSubstrateTemplateLastUsedLocked(key string, now time.Time) {
	if existing, ok := substrateTemplateLastUsed[key]; ok {
		if now.After(existing) {
			substrateTemplateLastUsed[key] = now
		}
		return
	}
	if len(substrateTemplateLastUsed) >= maxSubstrateTemplateLastUsed {
		var oldestKey string
		var oldestTime time.Time
		for k, t := range substrateTemplateLastUsed {
			if substrateTemplateInFlight[k] > 0 {
				continue
			}
			if oldestKey == "" || t.Before(oldestTime) {
				oldestKey = k
				oldestTime = t
			}
		}
		if oldestKey != "" {
			delete(substrateTemplateLastUsed, oldestKey)
			delete(substrateTemplateUseSeq, oldestKey)
		}
	}
	substrateTemplateLastUsed[key] = now
}

// acquireSubstrateTemplateUse pins (apiEndpoint, atespace, name) as in-flight
// and updates its last-used timestamp. The returned release func is idempotent
// (safe to invoke both explicitly after CreateActor and in a defer).
func acquireSubstrateTemplateUse(apiEndpoint, atespace, name string, now time.Time) func(time.Time) {
	key := substrateTemplateUsageKey(apiEndpoint, atespace, name)
	substrateTemplateUsageMu.Lock()
	substrateTemplateInFlight[key]++
	substrateTemplateUseSeq[key]++
	recordSubstrateTemplateLastUsedLocked(key, now)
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
			substrateTemplateUseSeq[key]++
			recordSubstrateTemplateLastUsedLocked(key, doneAt)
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

func snapshotSubstrateTemplateUseSeq(apiEndpoint string) map[string]uint64 {
	prefix := normalizeSubstrateAPIEndpoint(apiEndpoint) + "|"
	substrateTemplateUsageMu.Lock()
	snap := make(map[string]uint64)
	for k, seq := range substrateTemplateUseSeq {
		if strings.HasPrefix(k, prefix) {
			snap[k] = seq
		}
	}
	substrateTemplateUsageMu.Unlock()
	return snap
}

func isSubstrateTemplateActiveSince(key string, snapshotSeq uint64) bool {
	substrateTemplateUsageMu.Lock()
	active := substrateTemplateInFlight[key] > 0 || substrateTemplateUseSeq[key] != snapshotSeq
	substrateTemplateUsageMu.Unlock()
	return active
}

func touchSubstrateTemplateLastUsed(key string, now time.Time) {
	substrateTemplateUsageMu.Lock()
	recordSubstrateTemplateLastUsedLocked(key, now)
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

func pruneSubstrateTemplateLastUsed(apiEndpoint string, present map[string]bool) {
	prefix := normalizeSubstrateAPIEndpoint(apiEndpoint) + "|"
	substrateTemplateUsageMu.Lock()
	for k := range substrateTemplateLastUsed {
		if strings.HasPrefix(k, prefix) && !present[k] && substrateTemplateInFlight[k] == 0 {
			delete(substrateTemplateLastUsed, k)
		}
	}
	for k := range substrateTemplateUseSeq {
		if strings.HasPrefix(k, prefix) && !present[k] && substrateTemplateInFlight[k] == 0 {
			delete(substrateTemplateUseSeq, k)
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
	prevUseSeq := substrateTemplateUseSeq
	substrateTemplateInFlight = make(map[string]int)
	substrateTemplateLastUsed = make(map[string]time.Time)
	substrateTemplateUseSeq = make(map[string]uint64)
	substrateTemplateUsageMu.Unlock()
	return func() {
		substrateTemplateUsageMu.Lock()
		substrateTemplateInFlight = prevInFlight
		substrateTemplateLastUsed = prevLastUsed
		substrateTemplateUseSeq = prevUseSeq
		substrateTemplateUsageMu.Unlock()
	}
}

// templateGCInterval resolves V1SubstrateConfig.TemplateGCInterval: empty
// returns defaultTemplateGCInterval; "0s" returns 0 (disabled); positive
// durations shorter than substrate.MinTemplateGCInterval clamp to the floor.
func templateGCInterval(sc config.V1SubstrateConfig) time.Duration {
	if sc.TemplateGCInterval == "" {
		return defaultTemplateGCInterval
	}
	d, err := time.ParseDuration(sc.TemplateGCInterval)
	if err != nil || d < 0 {
		return defaultTemplateGCInterval
	}
	if d > 0 && d < substrate.MinTemplateGCInterval {
		return substrate.MinTemplateGCInterval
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
	if r == nil || r.client == nil {
		return res, fmt.Errorf("substrate: template GC: runtime control client is not initialized")
	}

	ttl := templateGCTTL(r.cfg)
	maxCount := templateGCMaxCount(r.cfg)
	if ttl == 0 && maxCount == 0 {
		return res, nil
	}

	apiEndpoint := r.APIEndpoint()
	preListSeq := snapshotSubstrateTemplateUseSeq(apiEndpoint)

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

	// Map each template's own golden tag and golden actor to the owning
	// template's ref key and UID so we do not mistake a template's own golden
	// tag or golden actor for an external reference (DeleteActorTemplate
	// removes the template together with its golden actor and golden tag).
	// In Substrate v1, both the golden actor and golden tag live in
	// tmpl.Metadata.Atespace named tmpl.Metadata.Uid (even when the golden
	// build failed or has not yet populated GoldenSnapshotStatus.GoldenTag).
	type goldenOwner struct {
		refKey string
		uid    string
	}
	goldenTagOwners := make(map[string]goldenOwner)
	goldenActorOwners := make(map[string]goldenOwner)
	presentUsageKeys := make(map[string]bool)
	for _, tmpl := range templates {
		atespace := tmpl.GetMetadata().GetAtespace()
		name := tmpl.GetMetadata().GetName()
		uid := tmpl.GetMetadata().GetUid()
		refKey := substrateTemplateRefKey(atespace, name)
		if isScionManagedTemplate(atespace, name) {
			presentUsageKeys[substrateTemplateUsageKey(apiEndpoint, atespace, name)] = true
		}
		if uid != "" {
			selfKey := substrateTemplateRefKey(atespace, uid)
			owner := goldenOwner{refKey: refKey, uid: uid}
			goldenActorOwners[selfKey] = owner
			goldenTagOwners[selfKey] = owner
			if gt := tmpl.GetStatus().GetGoldenSnapshotStatus().GetGoldenTag(); gt != nil && gt.GetName() != "" {
				gtAtespace := gt.GetAtespace()
				if gtAtespace == "" {
					gtAtespace = atespace
				}
				goldenTagOwners[substrateTemplateRefKey(gtAtespace, gt.GetName())] = owner
			}
		}
	}

	referencedByRef := make(map[string]bool)
	referencedByUID := make(map[string]bool)

	// Every non-golden actor in any state (running, resuming, suspended,
	// suspending, crashed, reverting, deleting) protects its ActorTemplate,
	// any template referenced by its snapshots, and any template whose golden
	// tag it was seeded from.
	for _, actor := range actors {
		actorAtespace := actor.GetMetadata().GetAtespace()
		actorName := actor.GetMetadata().GetName()
		actorKey := substrateTemplateRefKey(actorAtespace, actorName)

		var actorTmplRefKey string
		if ref := actor.GetActorTemplate(); ref != nil && ref.GetName() != "" {
			refAtespace := ref.GetAtespace()
			if refAtespace == "" {
				refAtespace = actorAtespace
			}
			actorTmplRefKey = substrateTemplateRefKey(refAtespace, ref.GetName())
		}

		// Do not let a template's own golden actor ({tmpl.Atespace, tmpl.UID})
		// count as an external reference to that same template: Substrate v1
		// retains a crashed golden actor until DeleteActorTemplate removes it,
		// and a stuck-unready build's golden actor likewise sits in the same
		// atespace. Fresh in-progress golden builds (< readyTimeout) remain
		// protected below by the !templateIsReady guard.
		if owner, isGolden := goldenActorOwners[actorKey]; isGolden && actorTmplRefKey == owner.refKey && actor.GetSourceTag() == nil {
			for _, snap := range actor.GetStatus().GetSnapshots() {
				if uid := snap.GetActorTemplateUid(); uid != "" && uid != owner.uid {
					referencedByUID[uid] = true
				}
			}
			continue
		}

		if actorTmplRefKey != "" {
			referencedByRef[actorTmplRefKey] = true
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
			if owner, ok := goldenTagOwners[substrateTemplateRefKey(stAtespace, st.GetName())]; ok {
				referencedByRef[owner.refKey] = true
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
		tagKey := substrateTemplateRefKey(tagAtespace, tagName)
		tagUID := tag.GetStatus().GetActorTemplateUid()
		snapUID := tag.GetStatus().GetSnapshot().GetActorTemplateUid()

		if owner, isGolden := goldenTagOwners[tagKey]; isGolden {
			uidMatchesOwner := (tagUID == "" || (owner.uid != "" && tagUID == owner.uid)) &&
				(snapUID == "" || (owner.uid != "" && snapUID == owner.uid))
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
		tmpl           *ateapipb.ActorTemplate
		atespace       string
		name           string
		uid            string
		usageKey       string
		lastUsed       time.Time
		evictImmediate bool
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

		refKey := substrateTemplateRefKey(atespace, name)
		usageKey := substrateTemplateUsageKey(apiEndpoint, atespace, name)
		uid := tmpl.GetMetadata().GetUid()
		if uid == "" {
			// Fail closed: never delete a template without a server-assigned
			// UID (cannot verify external UID references or send a UID
			// precondition on DeleteActorTemplate).
			runtimeLog().Warn("substrate: template GC skipping ActorTemplate with empty UID",
				"atespace", atespace, "template", name)
			res.SkippedActive++
			continue
		}

		if referencedByRef[refKey] || referencedByUID[uid] {
			touchSubstrateTemplateLastUsed(usageKey, now)
			res.SkippedReferenced++
			continue
		}
		if atespaceHasUnknownTag[atespace] {
			res.SkippedReferenced++
			continue
		}
		if isSubstrateTemplateActiveSince(usageKey, preListSeq[usageKey]) {
			res.SkippedActive++
			continue
		}
		if tmpl.GetMetadata().GetDeleteTime() != nil {
			res.SkippedActive++
			continue
		}

		failed := templateErrorMessage(tmpl) != ""
		stuckUnready := false
		if !templateIsReady(tmpl) && !failed {
			// Golden snapshot build may still be running (possibly from
			// another broker replica). Protect it for at least readyTimeout;
			// once older than readyTimeout without becoming ready, treat it as
			// a stuck/abandoned build eligible for immediate eviction so it
			// neither blocks future launches nor outranks healthy warm
			// templates under LRU-only GC.
			ct := templateCreateTime(tmpl)
			if ct.IsZero() || now.Sub(ct) < readyTimeout {
				res.SkippedActive++
				continue
			}
			stuckUnready = true
		}

		lastUsed := effectiveTemplateLastUsed(tmpl, usageKey, now)
		perAtespaceCandidates[atespace] = append(perAtespaceCandidates[atespace], gcCandidate{
			tmpl:           tmpl,
			atespace:       atespace,
			name:           name,
			uid:            uid,
			usageKey:       usageKey,
			lastUsed:       lastUsed,
			evictImmediate: failed || stuckUnready,
		})
	}

	var toDelete []gcCandidate
	for atespace, cands := range perAtespaceCandidates {
		selected := make([]bool, len(cands))
		selectedCount := 0

		// Pass 1: evict failed or timed-out-unready unreferenced golden
		// templates immediately, plus any candidate whose idle age meets or
		// exceeds TTL.
		for i, c := range cands {
			if c.evictImmediate || (ttl > 0 && !now.Before(c.lastUsed.Add(ttl))) {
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
		// Re-check activity right before deleting in case a local Run acquired
		// (and possibly already finished CreateActor + released) this template
		// after the pre-list snapshot.
		if isSubstrateTemplateActiveSince(c.usageKey, preListSeq[c.usageKey]) {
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
				deleteSubstrateTemplateLastUsed(c.usageKey)
				delete(presentUsageKeys, c.usageKey)
				continue
			case codes.Aborted, codes.FailedPrecondition:
				// Substrate v1 returns codes.Aborted on UID mismatch (template
				// concurrently replaced) or template-reconciler lease
				// contention; FailedPrecondition is handled identically for
				// defensive compatibility.
				touchSubstrateTemplateLastUsed(c.usageKey, now)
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
		deleteSubstrateTemplateLastUsed(c.usageKey)
		delete(presentUsageKeys, c.usageKey)
	}

	pruneSubstrateTemplateLastUsed(apiEndpoint, presentUsageKeys)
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
