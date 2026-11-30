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

package hub

import (
	"container/list"
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"golang.org/x/sync/singleflight"
)

const (
	// templateBatchMemoTTL bounds how long in-memory per-repo batch memo entries
	// live across concurrent and sequential Refresh All / `templates update --all`
	// requests.
	templateBatchMemoTTL = 45 * time.Second

	// templateBatchRefMax caps the number of ref resolution entries held in memory.
	templateBatchRefMax = 256

	// templateBatchTreeMax caps the number of decoded recursive root trees held in memory.
	templateBatchTreeMax = 32

	// templateBatchTreeMaxBytes caps total estimated memory across all cached root trees.
	templateBatchTreeMaxBytes int64 = 32 << 20

	// templateBatchSingleTreeMaxBytes caps the largest single root tree pinned in the LRU.
	// Larger trees are still served to in-flight singleflight callers without being pinned.
	templateBatchSingleTreeMaxBytes int64 = 8 << 20

	// templateBatchRefMaxSeenPaths caps per-entry seen-path tracking so a single
	// ref entry cannot grow unboundedly in memory.
	templateBatchRefMaxSeenPaths = 512

	// templateBatchFlightTimeout bounds detached singleflight calls when the
	// leader's context carries no deadline.
	templateBatchFlightTimeout = 30 * time.Second
)

// templateBatchRefKey scopes a memoized ref lookup by GitHub API host,
// repository, ref group (default branch, explicit ref, or first segment of a
// RefAmbiguous URL), and credential principal scope.
type templateBatchRefKey struct {
	apiHost string // lowercased
	owner   string // lowercased
	repo    string // lowercased
	refSpec string // "default" | "ref:<ref>" | "first:<firstSeg>"
	scope   string // githubfetch.Credential.EffectiveScope()
}

func (k templateBatchRefKey) flightKey() string {
	return k.apiHost + "\x00" + k.owner + "\x00" + k.repo + "\x00" + k.refSpec + "\x00" + k.scope
}

func newTemplateBatchRefKey(apiHost string, src githubfetch.Source, scope string) templateBatchRefKey {
	refSpec := "default"
	if len(src.RefAmbiguous) > 0 {
		refSpec = "first:" + src.RefAmbiguous[0]
	} else if src.Ref != "" {
		refSpec = "ref:" + src.Ref
	}
	return templateBatchRefKey{
		apiHost: strings.ToLower(apiHost),
		owner:   strings.ToLower(src.Owner),
		repo:    strings.ToLower(src.Repo),
		refSpec: refSpec,
		scope:   scope,
	}
}

func templateBatchCallerPath(src githubfetch.Source) string {
	if len(src.RefAmbiguous) > 0 {
		return "ambig:" + strings.Join(src.RefAmbiguous, "/")
	}
	return "path:" + strings.Trim(src.Path, "/")
}

// templateBatchPathDigest is a fixed-size SHA-256 digest of a caller path,
// bounding seenPaths memory regardless of raw caller path length.
type templateBatchPathDigest [sha256.Size]byte

func templateBatchCallerPathDigest(callerPath string) templateBatchPathDigest {
	return sha256.Sum256([]byte(callerPath))
}

type templateBatchRefEntry struct {
	key         templateBatchRefKey
	resolvedRef string
	commitSHA   string
	kind        githubfetch.RefKind
	etag        string
	expiresAt   time.Time
	seenPaths   map[templateBatchPathDigest]struct{}
}

// templateBatchTreeKey scopes a memoized recursive root git tree by GitHub API
// host, repository, immutable 40-char commit SHA, and credential principal scope.
type templateBatchTreeKey struct {
	apiHost   string // lowercased
	owner     string // lowercased
	repo      string // lowercased
	commitSHA string // 40-char lowercase hex SHA
	scope     string // githubfetch.Credential.EffectiveScope()
}

func (k templateBatchTreeKey) flightKey() string {
	return k.apiHost + "\x00" + k.owner + "\x00" + k.repo + "\x00" + k.commitSHA + "\x00" + k.scope
}

func newTemplateBatchTreeKey(apiHost, owner, repo, commitSHA, scope string) templateBatchTreeKey {
	return templateBatchTreeKey{
		apiHost:   strings.ToLower(apiHost),
		owner:     strings.ToLower(owner),
		repo:      strings.ToLower(repo),
		commitSHA: strings.ToLower(commitSHA),
		scope:     scope,
	}
}

type templateBatchTreeEntry struct {
	key       templateBatchTreeKey
	rootTree  githubfetch.RootTree
	truncated bool
	estBytes  int64
	expiresAt time.Time
}

// templateBatchMemo is an in-process, bounded LRU + short-TTL memo with
// singleflight coalescing for template ref resolutions and recursive root git
// trees. Its zero value is ready for use. Every key includes the credential's
// EffectiveScope so cached data never crosses GitHub principals.
type templateBatchMemo struct {
	mu sync.Mutex

	refOrder *list.List
	refItems map[templateBatchRefKey]*list.Element

	treeOrder *list.List
	treeItems map[templateBatchTreeKey]*list.Element
	treeBytes int64

	refFlight  singleflight.Group
	treeFlight singleflight.Group

	// Optional test overrides; zero values select production defaults.
	ttl                time.Duration
	maxRefs            int
	maxTrees           int
	maxTreeBytes       int64
	maxSingleTreeBytes int64
}

func (m *templateBatchMemo) effectiveTTL() time.Duration {
	if m.ttl > 0 {
		return m.ttl
	}
	return templateBatchMemoTTL
}

func (m *templateBatchMemo) effectiveMaxRefs() int {
	if m.maxRefs > 0 {
		return m.maxRefs
	}
	return templateBatchRefMax
}

func (m *templateBatchMemo) effectiveMaxTrees() int {
	if m.maxTrees > 0 {
		return m.maxTrees
	}
	return templateBatchTreeMax
}

func (m *templateBatchMemo) effectiveMaxTreeBytes() int64 {
	if m.maxTreeBytes > 0 {
		return m.maxTreeBytes
	}
	return templateBatchTreeMaxBytes
}

func (m *templateBatchMemo) effectiveMaxSingleTreeBytes() int64 {
	if m.maxSingleTreeBytes > 0 {
		return m.maxSingleTreeBytes
	}
	return templateBatchSingleTreeMaxBytes
}

// lookupRefForBatch returns a non-expired ref memo hit if callerPath has not
// already been served by this entry. Repeat refreshes of the exact same
// template path bypass the ref memo so they run conditional If-None-Match
// validation against upstream. Once a new upstream flight completes, putRef
// replaces the entry with the newly validated result and resets seenPaths to
// {originPath} so the next batch of siblings can share that fresh validation;
// staleness stays bounded by templateBatchMemoTTL (45s).
func (m *templateBatchMemo) lookupRefForBatch(key templateBatchRefKey, callerPath string, now time.Time) (templateBatchRefEntry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refItems == nil {
		return templateBatchRefEntry{}, false
	}
	elem, ok := m.refItems[key]
	if !ok {
		return templateBatchRefEntry{}, false
	}
	entry := elem.Value.(*templateBatchRefEntry)
	if !now.Before(entry.expiresAt) {
		delete(m.refItems, key)
		m.refOrder.Remove(elem)
		return templateBatchRefEntry{}, false
	}
	digest := templateBatchCallerPathDigest(callerPath)
	if _, seen := entry.seenPaths[digest]; seen {
		return templateBatchRefEntry{}, false
	}
	if len(entry.seenPaths) < templateBatchRefMaxSeenPaths {
		entry.seenPaths[digest] = struct{}{}
	}
	m.refOrder.MoveToFront(elem)
	return *entry, true
}

func (m *templateBatchMemo) putRef(key templateBatchRefKey, entry templateBatchRefEntry, originPath string, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refItems == nil {
		m.refOrder = list.New()
		m.refItems = make(map[templateBatchRefKey]*list.Element)
	}
	entry.key = key
	entry.expiresAt = now.Add(m.effectiveTTL())
	entry.seenPaths = map[templateBatchPathDigest]struct{}{templateBatchCallerPathDigest(originPath): {}}

	if elem, ok := m.refItems[key]; ok {
		elem.Value = &entry
		m.refOrder.MoveToFront(elem)
		return
	}
	elem := m.refOrder.PushFront(&entry)
	m.refItems[key] = elem

	maxRefs := m.effectiveMaxRefs()
	for m.refOrder.Len() > maxRefs {
		back := m.refOrder.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(*templateBatchRefEntry)
		delete(m.refItems, evicted.key)
		m.refOrder.Remove(back)
	}
}

func (m *templateBatchMemo) markRefSeenPath(key templateBatchRefKey, callerPath string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refItems == nil {
		return
	}
	elem, ok := m.refItems[key]
	if !ok {
		return
	}
	entry := elem.Value.(*templateBatchRefEntry)
	if len(entry.seenPaths) < templateBatchRefMaxSeenPaths {
		entry.seenPaths[templateBatchCallerPathDigest(callerPath)] = struct{}{}
	}
}

// deleteRefIfMatches removes key from the ref memo when src matches the
// memoized entry. For unambiguous refs it always removes key; for RefAmbiguous
// keys ("first:<firstSeg>"), it removes key only if the memoized resolvedRef
// is a segment prefix of src.RefAmbiguous so a missing sibling branch does not
// evict a different valid branch sharing the same first segment.
func (m *templateBatchMemo) deleteRefIfMatches(key templateBatchRefKey, src githubfetch.Source) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refItems == nil {
		return
	}
	elem, ok := m.refItems[key]
	if !ok {
		return
	}
	if len(src.RefAmbiguous) > 0 {
		entry := elem.Value.(*templateBatchRefEntry)
		if _, match := disambiguatedSourceFromCache(src, "ref:"+entry.resolvedRef); !match {
			return
		}
	}
	delete(m.refItems, key)
	m.refOrder.Remove(elem)
}

func (m *templateBatchMemo) getTree(key templateBatchTreeKey, now time.Time) (templateBatchTreeEntry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.treeItems == nil {
		return templateBatchTreeEntry{}, false
	}
	elem, ok := m.treeItems[key]
	if !ok {
		return templateBatchTreeEntry{}, false
	}
	entry := elem.Value.(*templateBatchTreeEntry)
	if !now.Before(entry.expiresAt) {
		m.removeTreeElemLocked(elem)
		return templateBatchTreeEntry{}, false
	}
	m.treeOrder.MoveToFront(elem)
	return *entry, true
}

func (m *templateBatchMemo) putTree(key templateBatchTreeKey, entry templateBatchTreeEntry, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if entry.estBytes < 0 {
		entry.estBytes = 0
	}
	if entry.estBytes > m.effectiveMaxSingleTreeBytes() {
		return
	}
	if m.treeItems == nil {
		m.treeOrder = list.New()
		m.treeItems = make(map[templateBatchTreeKey]*list.Element)
	}

	entry.key = key
	entry.expiresAt = now.Add(m.effectiveTTL())

	if elem, ok := m.treeItems[key]; ok {
		prev := elem.Value.(*templateBatchTreeEntry)
		m.treeBytes -= prev.estBytes
		elem.Value = &entry
		m.treeBytes += entry.estBytes
		m.treeOrder.MoveToFront(elem)
	} else {
		elem := m.treeOrder.PushFront(&entry)
		m.treeItems[key] = elem
		m.treeBytes += entry.estBytes
	}

	maxTrees := m.effectiveMaxTrees()
	maxBytes := m.effectiveMaxTreeBytes()
	for m.treeOrder.Len() > maxTrees || (m.treeBytes > maxBytes && m.treeOrder.Len() > 0) {
		back := m.treeOrder.Back()
		if back == nil {
			break
		}
		m.removeTreeElemLocked(back)
	}
}

func (m *templateBatchMemo) deleteTree(key templateBatchTreeKey) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if elem, ok := m.treeItems[key]; ok {
		m.removeTreeElemLocked(elem)
	}
}

func (m *templateBatchMemo) removeTreeElemLocked(elem *list.Element) {
	evicted := elem.Value.(*templateBatchTreeEntry)
	delete(m.treeItems, evicted.key)
	m.treeOrder.Remove(elem)
	m.treeBytes -= evicted.estBytes
	if m.treeBytes < 0 {
		m.treeBytes = 0
	}
}

// purgeRepoScope removes all ref and root-tree memo entries matching
// (apiHost, owner, repo, scope) without touching any other repository or
// principal scope.
func (m *templateBatchMemo) purgeRepoScope(apiHost, owner, repo, scope string) {
	hostL := strings.ToLower(apiHost)
	ownerL := strings.ToLower(owner)
	repoL := strings.ToLower(repo)

	m.mu.Lock()
	defer m.mu.Unlock()

	for k, elem := range m.refItems {
		if k.apiHost == hostL && k.owner == ownerL && k.repo == repoL && k.scope == scope {
			delete(m.refItems, k)
			m.refOrder.Remove(elem)
		}
	}
	for k, elem := range m.treeItems {
		if k.apiHost == hostL && k.owner == ownerL && k.repo == repoL && k.scope == scope {
			m.removeTreeElemLocked(elem)
		}
	}
}

func classifyBatchFlightCtxErr(ctxErr error, repo string, cred githubfetch.Credential, now time.Time) error {
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return githubfetch.ClassifyRemoteFetchError(ctxErr, repo, cred, now)
	}
	return ctxErr
}

func isBatchFlightTimeoutOrCanceled(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var ghe *githubfetch.Error
	return errors.As(err, &ghe) && ghe.Kind == githubfetch.KindTimeout
}

func missingRootTreePathError(resolvedSrc githubfetch.Source, cred githubfetch.Credential) error {
	return &githubfetch.Error{
		Kind:           githubfetch.KindNotFound,
		Provider:       scm.GitHub,
		Status:         http.StatusNotFound,
		Repo:           resolvedSrc.RepoSlug(),
		CredKind:       cred.Kind,
		Hint:           cred.Hint,
		RepoAccessible: true,
	}
}

func detachedFlightContext(parent context.Context, fallback time.Duration) (context.Context, context.CancelFunc) {
	timeout := fallback
	if timeout <= 0 {
		timeout = templateBatchFlightTimeout
	}
	if deadline, ok := parent.Deadline(); ok {
		rem := time.Until(deadline)
		if rem > 2*time.Minute {
			rem = 2 * time.Minute
		}
		if rem < 0 {
			rem = 0
		}
		timeout = rem
	}
	return context.WithTimeout(context.WithoutCancel(parent), timeout)
}

func waitBatchFlight(ctx context.Context, ch <-chan singleflight.Result) (singleflight.Result, error) {
	select {
	case r := <-ch:
		return r, nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// When the flight shares this caller's deadline, give it a brief
			// moment to finish tearing down its outbound HTTP request and
			// deliver its classified timeout error.
			timer := time.NewTimer(25 * time.Millisecond)
			defer timer.Stop()
			select {
			case r := <-ch:
				return r, nil
			case <-timer.C:
			}
		}
		return singleflight.Result{}, ctx.Err()
	}
}

type templateBatchRefFlightResult struct {
	resolved    githubfetch.ResolvedRef
	resolvedSrc githubfetch.Source
	originPath  string
}

type templateBatchTreeFlightResult struct {
	rootTree  githubfetch.RootTree
	truncated bool
}

// listTemplateGitHubTree resolves the git tree for resolvedSrc.Path at
// commitSHA using the per-repo root-tree batch memo (coalesced via
// singleflight and keyed by repo, commit, and credential principal scope).
// When the root tree is truncated or exceeds the response byte cap, it falls
// back cleanly to per-path client.ListTree. When a non-truncated root tree is
// obtained and does not contain a matching tree entry for resolvedSrc.Path, it
// returns a synthesized KindNotFound with RepoAccessible=true without issuing
// a redundant per-path request or purging the repo+scope memo.
func (s *Server) listTemplateGitHubTree(
	ctx context.Context,
	client *githubfetch.Client,
	resolvedSrc githubfetch.Source,
	commitSHA string,
	cred githubfetch.Credential,
	lim githubfetch.Limits,
) (githubfetch.Tree, error) {
	ep := client.Endpoint()
	scope := cred.EffectiveScope()
	treeKey := newTemplateBatchTreeKey(ep.APIHost(), resolvedSrc.Owner, resolvedSrc.Repo, commitSHA, scope)

	if entry, hit := s.templateBatch.getTree(treeKey, s.ghClockNow()); hit {
		if entry.truncated {
			return s.listTemplateGitHubTreePerPath(ctx, client, resolvedSrc, commitSHA, cred, lim)
		}
		tree, found, err := entry.rootTree.Slice(resolvedSrc.Path, lim)
		if err != nil {
			return githubfetch.Tree{}, err
		}
		if found {
			return tree, nil
		}
		return githubfetch.Tree{}, missingRootTreePathError(resolvedSrc, cred)
	}

	isLeader := false
	ch := s.templateBatch.treeFlight.DoChan(treeKey.flightKey(), func() (any, error) {
		isLeader = true
		flightCtx, cancel := detachedFlightContext(ctx, lim.Timeout)
		defer cancel()
		return s.fetchTemplateGitHubRootTree(flightCtx, client, resolvedSrc, commitSHA, cred, treeKey)
	})

	r, waitErr := waitBatchFlight(ctx, ch)
	if waitErr != nil {
		return githubfetch.Tree{}, classifyBatchFlightCtxErr(waitErr, resolvedSrc.RepoSlug(), cred, s.ghClockNow())
	}
	var res templateBatchTreeFlightResult
	if r.Err != nil {
		if !isLeader && ctx.Err() == nil && isBatchFlightTimeoutOrCanceled(r.Err) {
			var retryErr error
			res, retryErr = s.fetchTemplateGitHubRootTree(ctx, client, resolvedSrc, commitSHA, cred, treeKey)
			if retryErr != nil {
				return githubfetch.Tree{}, retryErr
			}
		} else {
			return githubfetch.Tree{}, r.Err
		}
	} else {
		res = r.Val.(templateBatchTreeFlightResult)
	}
	if res.truncated {
		return s.listTemplateGitHubTreePerPath(ctx, client, resolvedSrc, commitSHA, cred, lim)
	}
	tree, found, err := res.rootTree.Slice(resolvedSrc.Path, lim)
	if err != nil {
		return githubfetch.Tree{}, err
	}
	if found {
		return tree, nil
	}
	return githubfetch.Tree{}, missingRootTreePathError(resolvedSrc, cred)
}

func (s *Server) fetchTemplateGitHubRootTree(
	ctx context.Context,
	client *githubfetch.Client,
	resolvedSrc githubfetch.Source,
	commitSHA string,
	cred githubfetch.Credential,
	treeKey templateBatchTreeKey,
) (templateBatchTreeFlightResult, error) {
	ep := client.Endpoint()
	scope := cred.EffectiveScope()
	rt, err := client.ListRootTree(ctx, resolvedSrc, commitSHA, cred)
	if err != nil {
		var ghe *githubfetch.Error
		if errors.As(err, &ghe) && ghe.Kind == githubfetch.KindTooLarge {
			// Root tree JSON exceeded maxTreeResponseBytes: memoize as
			// truncated so callers fall back to per-path ListTree.
			s.templateBatch.putTree(treeKey, templateBatchTreeEntry{
				key:       treeKey,
				truncated: true,
				estBytes:  128,
			}, s.ghClockNow())
			return templateBatchTreeFlightResult{truncated: true}, nil
		}
		if isGHAuthoritativeDenial(err) {
			if scope == githubfetch.AnonScope && errors.As(err, &ghe) && ghe.Kind == githubfetch.KindNotFound {
				s.templateBatch.deleteTree(treeKey)
			} else {
				s.deleteGHRepoScopeCache(ctx, ep, resolvedSrc.Owner, resolvedSrc.Repo, scope)
			}
		}
		return templateBatchTreeFlightResult{}, err
	}

	s.templateBatch.putTree(treeKey, templateBatchTreeEntry{
		key:       treeKey,
		rootTree:  rt,
		truncated: rt.Truncated,
		estBytes:  rt.EstimatedBytes(),
	}, s.ghClockNow())
	return templateBatchTreeFlightResult{rootTree: rt, truncated: rt.Truncated}, nil
}

func (s *Server) listTemplateGitHubTreePerPath(
	ctx context.Context,
	client *githubfetch.Client,
	resolvedSrc githubfetch.Source,
	commitSHA string,
	cred githubfetch.Credential,
	lim githubfetch.Limits,
) (githubfetch.Tree, error) {
	tree, err := client.ListTree(ctx, resolvedSrc, commitSHA, cred, lim)
	if err != nil && isGHAuthoritativeDenial(err) {
		ep := client.Endpoint()
		scope := cred.EffectiveScope()
		var ghe *githubfetch.Error
		if !errors.As(err, &ghe) || ghe.Kind != githubfetch.KindNotFound || (scope != githubfetch.AnonScope && !ghe.RepoAccessible) {
			s.deleteGHRepoScopeCache(ctx, ep, resolvedSrc.Owner, resolvedSrc.Repo, scope)
		}
	}
	return tree, err
}

// lookupTemplateBatchTreeSHA checks whether a non-truncated recursive root tree
// for (apiHost, owner, repo, commitSHA, scope) is already memoized and, if so,
// returns the subfolder's TreeSHA without issuing any GitHub API call.
func (s *Server) lookupTemplateBatchTreeSHA(apiHost, owner, repo, commitSHA, subpath, scope string) (string, bool) {
	treeKey := newTemplateBatchTreeKey(apiHost, owner, repo, commitSHA, scope)
	entry, hit := s.templateBatch.getTree(treeKey, s.ghClockNow())
	if !hit || entry.truncated {
		return "", false
	}
	tree, found, err := entry.rootTree.Slice(subpath, s.templateDriftLimits())
	if err != nil || !found || tree.TreeSHA == "" {
		return "", false
	}
	return tree.TreeSHA, true
}
