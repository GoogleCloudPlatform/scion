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
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (m *templateBatchMemo) currentTreeBytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.treeBytes
}

func TestTemplateBatchMemo_BoundsAndEviction(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	t.Run("ref LRU evicts oldest entry when maxRefs exceeded", func(t *testing.T) {
		var m templateBatchMemo
		m.maxRefs = 2
		m.ttl = 30 * time.Second

		k1 := templateBatchRefKey{apiHost: "api.github.com", owner: "acme", repo: "r1", refSpec: "first:main", scope: githubfetch.AnonScope}
		k2 := templateBatchRefKey{apiHost: "api.github.com", owner: "acme", repo: "r2", refSpec: "first:main", scope: githubfetch.AnonScope}
		k3 := templateBatchRefKey{apiHost: "api.github.com", owner: "acme", repo: "r3", refSpec: "first:main", scope: githubfetch.AnonScope}

		m.putRef(k1, templateBatchRefEntry{key: k1, resolvedRef: "main", commitSHA: strings.Repeat("1", 40)}, "ambig:main/t1", now)
		m.putRef(k2, templateBatchRefEntry{key: k2, resolvedRef: "main", commitSHA: strings.Repeat("2", 40)}, "ambig:main/t1", now)
		// Touch k1 so k2 becomes least-recently-used.
		_, hit := m.lookupRefForBatch(k1, "ambig:main/t2", now)
		require.True(t, hit)

		m.putRef(k3, templateBatchRefEntry{key: k3, resolvedRef: "main", commitSHA: strings.Repeat("3", 40)}, "ambig:main/t1", now)

		_, hit1 := m.lookupRefForBatch(k1, "ambig:main/t3", now)
		_, hit2 := m.lookupRefForBatch(k2, "ambig:main/t2", now)
		_, hit3 := m.lookupRefForBatch(k3, "ambig:main/t2", now)
		assert.True(t, hit1, "recently used k1 should remain")
		assert.False(t, hit2, "LRU k2 should be evicted")
		assert.True(t, hit3, "newest k3 should remain")
	})

	t.Run("tree LRU enforces count, total byte budget, and single-tree cap", func(t *testing.T) {
		var m templateBatchMemo
		m.maxTrees = 3
		m.maxTreeBytes = 1000
		m.maxSingleTreeBytes = 600
		m.ttl = 30 * time.Second

		k1 := templateBatchTreeKey{apiHost: "api.github.com", owner: "acme", repo: "r1", commitSHA: strings.Repeat("a", 40), scope: githubfetch.AnonScope}
		k2 := templateBatchTreeKey{apiHost: "api.github.com", owner: "acme", repo: "r2", commitSHA: strings.Repeat("b", 40), scope: githubfetch.AnonScope}
		k3 := templateBatchTreeKey{apiHost: "api.github.com", owner: "acme", repo: "r3", commitSHA: strings.Repeat("c", 40), scope: githubfetch.AnonScope}
		kBig := templateBatchTreeKey{apiHost: "api.github.com", owner: "acme", repo: "big", commitSHA: strings.Repeat("d", 40), scope: githubfetch.AnonScope}

		// Oversized single tree (> maxSingleTreeBytes) is not pinned.
		m.putTree(kBig, templateBatchTreeEntry{key: kBig, estBytes: 700}, now)
		_, hitBig := m.getTree(kBig, now)
		assert.False(t, hitBig, "single tree exceeding maxSingleTreeBytes must not be pinned")

		// Two 450-byte trees fit within 1000-byte budget.
		m.putTree(k1, templateBatchTreeEntry{key: k1, estBytes: 450}, now)
		m.putTree(k2, templateBatchTreeEntry{key: k2, estBytes: 450}, now)
		assert.Equal(t, int64(900), m.currentTreeBytes())

		// Adding a third 450-byte tree must evict k1 to stay <= 1000 bytes.
		m.putTree(k3, templateBatchTreeEntry{key: k3, estBytes: 450}, now)
		assert.LessOrEqual(t, m.currentTreeBytes(), int64(1000))
		_, hit1 := m.getTree(k1, now)
		_, hit2 := m.getTree(k2, now)
		_, hit3 := m.getTree(k3, now)
		assert.False(t, hit1, "k1 should be evicted to respect maxTreeBytes")
		assert.True(t, hit2)
		assert.True(t, hit3)
	})

	t.Run("TTL expiry evicts ref and tree entries", func(t *testing.T) {
		var m templateBatchMemo
		m.ttl = 30 * time.Second

		rk := templateBatchRefKey{apiHost: "api.github.com", owner: "acme", repo: "r1", refSpec: "first:main", scope: githubfetch.AnonScope}
		tk := templateBatchTreeKey{apiHost: "api.github.com", owner: "acme", repo: "r1", commitSHA: strings.Repeat("a", 40), scope: githubfetch.AnonScope}

		m.putRef(rk, templateBatchRefEntry{key: rk, resolvedRef: "main", commitSHA: strings.Repeat("a", 40)}, "ambig:main/t1", now)
		m.putTree(tk, templateBatchTreeEntry{key: tk, estBytes: 256}, now)

		later := now.Add(31 * time.Second)
		_, rHit := m.lookupRefForBatch(rk, "ambig:main/t2", later)
		_, tHit := m.getTree(tk, later)
		assert.False(t, rHit, "expired ref entry must miss")
		assert.False(t, tHit, "expired tree entry must miss")
		assert.Equal(t, int64(0), m.currentTreeBytes())
	})

	t.Run("purgeRepoScope removes only matching repo and principal scope", func(t *testing.T) {
		var m templateBatchMemo
		m.ttl = 60 * time.Second

		scopeA := "secret:aaaa"
		scopeB := "secret:bbbb"
		rkA := templateBatchRefKey{apiHost: "api.github.com", owner: "acme", repo: "repo", refSpec: "first:main", scope: scopeA}
		rkB := templateBatchRefKey{apiHost: "api.github.com", owner: "acme", repo: "repo", refSpec: "first:main", scope: scopeB}
		tkA := templateBatchTreeKey{apiHost: "api.github.com", owner: "acme", repo: "repo", commitSHA: strings.Repeat("a", 40), scope: scopeA}
		tkB := templateBatchTreeKey{apiHost: "api.github.com", owner: "acme", repo: "repo", commitSHA: strings.Repeat("a", 40), scope: scopeB}

		m.putRef(rkA, templateBatchRefEntry{key: rkA, resolvedRef: "main", commitSHA: strings.Repeat("a", 40)}, "ambig:main/t1", now)
		m.putRef(rkB, templateBatchRefEntry{key: rkB, resolvedRef: "main", commitSHA: strings.Repeat("a", 40)}, "ambig:main/t1", now)
		m.putTree(tkA, templateBatchTreeEntry{key: tkA, estBytes: 200}, now)
		m.putTree(tkB, templateBatchTreeEntry{key: tkB, estBytes: 200}, now)

		m.purgeRepoScope("api.github.com", "ACME", "REPO", scopeA)

		_, rHitA := m.lookupRefForBatch(rkA, "ambig:main/t2", now)
		_, rHitB := m.lookupRefForBatch(rkB, "ambig:main/t2", now)
		_, tHitA := m.getTree(tkA, now)
		_, tHitB := m.getTree(tkB, now)
		assert.False(t, rHitA, "scopeA ref must be purged")
		assert.False(t, tHitA, "scopeA tree must be purged")
		assert.True(t, rHitB, "scopeB ref must survive")
		assert.True(t, tHitB, "scopeB tree must survive")
		assert.Equal(t, int64(200), m.currentTreeBytes())
	})
}

type blockingDoer struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	calls   atomic.Int32
	sha     string
}

func (d *blockingDoer) Open(ctx context.Context, r githubfetch.Request) (*githubfetch.Response, error) {
	d.calls.Add(1)
	d.once.Do(func() { close(d.started) })
	select {
	case <-d.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if strings.Contains(r.URL, "/git/trees/") {
		payload := map[string]any{
			"sha":       strings.Repeat("9", 40),
			"truncated": false,
			"tree": []map[string]any{
				{"path": "templates/t1", "mode": "040000", "type": "tree", "sha": strings.Repeat("1", 40)},
				{"path": "templates/t1/scion-agent.yaml", "mode": "100644", "type": "blob", "sha": strings.Repeat("2", 40), "size": 10},
				{"path": "templates/t2", "mode": "040000", "type": "tree", "sha": strings.Repeat("3", 40)},
				{"path": "templates/t2/scion-agent.yaml", "mode": "100644", "type": "blob", "sha": strings.Repeat("4", 40), "size": 10},
			},
		}
		b, _ := json.Marshal(payload)
		return &githubfetch.Response{
			Status: http.StatusOK,
			Header: http.Header{"Content-Type": {"application/json"}},
			Body:   io.NopCloser(strings.NewReader(string(b))),
		}, nil
	}
	b, _ := json.Marshal([]map[string]any{
		{"ref": "refs/heads/main", "object": map[string]any{"type": "commit", "sha": d.sha}},
	})
	return &githubfetch.Response{
		Status: http.StatusOK,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   io.NopCloser(strings.NewReader(string(b))),
	}, nil
}

func TestTemplateBatchMemo_SingleflightLeaderCancelDoesNotFailFollower(t *testing.T) {
	const commitSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	srv := &Server{}
	doer := &blockingDoer{
		started: make(chan struct{}),
		release: make(chan struct{}),
		sha:     commitSHA,
	}
	client := githubfetch.New(githubfetch.Options{
		Endpoint:   githubfetch.DefaultEndpoint(),
		Doer:       doer,
		Cooldown:   githubfetch.NewCooldown(nil),
		MaxRetries: 0,
	})

	src1 := githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/t1"}
	src2 := githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/t2"}

	leaderCtx, leaderCancel := context.WithCancel(context.Background())
	defer leaderCancel()

	var leaderErr, followerErr error
	var followerTree githubfetch.Tree
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		_, leaderErr = srv.listTemplateGitHubTree(leaderCtx, client, src1, commitSHA, githubfetch.Credential{}, githubfetch.ImportHostedLimits())
	}()

	<-doer.started

	go func() {
		defer wg.Done()
		followerTree, followerErr = srv.listTemplateGitHubTree(context.Background(), client, src2, commitSHA, githubfetch.Credential{}, githubfetch.ImportHostedLimits())
	}()

	// Give follower a brief moment to join the singleflight, then cancel leader and release upstream.
	time.Sleep(25 * time.Millisecond)
	leaderCancel()
	close(doer.release)
	wg.Wait()

	assert.ErrorIs(t, leaderErr, context.Canceled)
	require.NoError(t, followerErr, "follower must succeed even when leader cancels")
	assert.Equal(t, strings.Repeat("3", 40), followerTree.TreeSHA)
	assert.Equal(t, int32(1), doer.calls.Load(), "leader and follower must coalesce into 1 upstream root tree call")
}

type reviewFixDoer struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	calls   atomic.Int32

	mu                     sync.Mutex
	treeURLs               []string
	authHeaders            []string
	emptyMatchRefs         bool
	forceTreeStatus        int
	truncateRootTree       bool
	forcePerPathTreeStatus int
	byAuthCommitSHA        map[string]string
	byAuthTreeSHA          map[string]string
}

func (d *reviewFixDoer) Open(ctx context.Context, r githubfetch.Request) (*githubfetch.Response, error) {
	d.calls.Add(1)
	d.mu.Lock()
	d.authHeaders = append(d.authHeaders, r.Authorization)
	emptyMatch := d.emptyMatchRefs
	forceTree := d.forceTreeStatus
	truncateRoot := d.truncateRootTree
	forcePerPathTree := d.forcePerPathTreeStatus
	commitSHA := d.byAuthCommitSHA[r.Authorization]
	treeSHA := d.byAuthTreeSHA[r.Authorization]
	d.mu.Unlock()

	if d.started != nil {
		d.once.Do(func() { close(d.started) })
		select {
		case <-d.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	js := func(st int, v any) (*githubfetch.Response, error) {
		b, _ := json.Marshal(v)
		return &githubfetch.Response{
			Status: st,
			Header: http.Header{"Content-Type": {"application/json"}},
			Body:   io.NopCloser(strings.NewReader(string(b))),
		}, nil
	}

	switch {
	case strings.Contains(r.URL, "/git/matching-refs/heads/release"):
		if emptyMatch {
			return js(http.StatusOK, []map[string]any{})
		}
		sha := commitSHA
		if sha == "" {
			sha = strings.Repeat("b", 40)
		}
		return js(http.StatusOK, []map[string]any{
			{"ref": "refs/heads/release/v2", "object": map[string]any{"type": "commit", "sha": sha}},
		})
	case strings.Contains(r.URL, "/git/matching-refs/heads/main"):
		if emptyMatch {
			return js(http.StatusOK, []map[string]any{})
		}
		sha := commitSHA
		if sha == "" {
			sha = strings.Repeat("a", 40)
		}
		return js(http.StatusOK, []map[string]any{
			{"ref": "refs/heads/main", "object": map[string]any{"type": "commit", "sha": sha}},
		})
	case strings.Contains(r.URL, "/git/matching-refs/tags/"):
		return js(http.StatusOK, []map[string]any{})
	case strings.Contains(r.URL, "/commits/"):
		sha := commitSHA
		if sha == "" {
			sha = strings.Repeat("a", 40)
		}
		return &githubfetch.Response{
			Status: http.StatusOK,
			Header: http.Header{"Content-Type": {"application/vnd.github.sha"}},
			Body:   io.NopCloser(strings.NewReader(sha)),
		}, nil
	case strings.Contains(r.URL, "/git/trees/"):
		d.mu.Lock()
		d.treeURLs = append(d.treeURLs, r.URL)
		d.mu.Unlock()
		if forceTree != 0 {
			return js(forceTree, map[string]any{"message": "forced"})
		}
		t1SHA := treeSHA
		if t1SHA == "" {
			t1SHA = strings.Repeat("1", 40)
		}
		if tail := r.URL[strings.Index(r.URL, "/git/trees/"):]; strings.Contains(tail, "recursive=1") && !strings.Contains(tail, "%3A") && !strings.Contains(tail, ":") {
			if truncateRoot {
				return js(http.StatusOK, map[string]any{
					"sha":       strings.Repeat("9", 40),
					"truncated": true,
					"tree":      []map[string]any{},
				})
			}
			return js(http.StatusOK, map[string]any{
				"sha":       strings.Repeat("9", 40),
				"truncated": false,
				"tree": []map[string]any{
					{"path": "templates/t1", "mode": "040000", "type": "tree", "sha": t1SHA},
					{"path": "templates/t1/a.yaml", "mode": "100644", "type": "blob", "sha": strings.Repeat("2", 40), "size": 10},
				},
			})
		}
		if forcePerPathTree != 0 {
			return js(forcePerPathTree, map[string]any{"message": "forced per-path"})
		}
		return js(http.StatusNotFound, map[string]any{"message": "Not Found"})
	}
	return js(http.StatusNotFound, map[string]any{"message": "Not Found"})
}

func newReviewFixClient(d githubfetch.Doer) *githubfetch.Client {
	return githubfetch.New(githubfetch.Options{
		Endpoint:   githubfetch.DefaultEndpoint(),
		Doer:       d,
		Cooldown:   githubfetch.NewCooldown(nil),
		MaxRetries: 0,
	})
}

// Required 1: ambiguous ref siblings coalesce on "first:release"; when the
// leader's ref is missing (synthesized RepoAccessible 404), a coalesced
// follower whose ref exists must still succeed via uncached fallback.
func TestTemplateBatchMemo_AmbiguousLeaderErrorDoesNotPoisonFollower(t *testing.T) {
	srv := &Server{}
	d := &reviewFixDoer{started: make(chan struct{}), release: make(chan struct{})}
	client := newReviewFixClient(d)
	cred := githubfetch.Credential{Kind: githubfetch.CredSecret, Token: "tok"}
	leader := githubfetch.Source{Owner: "acme", Repo: "repo", RefAmbiguous: []string{"release", "gone", "t1"}}
	follower := githubfetch.Source{Owner: "acme", Repo: "repo", RefAmbiguous: []string{"release", "v2", "t2"}}

	var lErr, fErr error
	var fResolved githubfetch.ResolvedRef
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _, lErr = srv.resolveTemplateGitHubRef(context.Background(), client, leader, "u1", cred)
	}()
	<-d.started
	go func() {
		defer wg.Done()
		fResolved, _, fErr = srv.resolveTemplateGitHubRef(context.Background(), client, follower, "u2", cred)
	}()
	time.Sleep(50 * time.Millisecond)
	close(d.release)
	wg.Wait()

	var ghe *githubfetch.Error
	require.ErrorAs(t, lErr, &ghe)
	assert.Equal(t, githubfetch.KindNotFound, ghe.Kind)
	assert.True(t, ghe.RepoAccessible)
	require.NoError(t, fErr, "follower with existing ref release/v2 must not fail with leader's missing-ref error")
	assert.Equal(t, strings.Repeat("b", 40), fResolved.CommitSHA)
}

// Required 2: a leader with a tight deadline (such as the 2s drift budget)
// must not fail coalesced followers that have no deadline (or a longer
// deadline), whether for a different path or the same path, on both ref and
// root-tree flights.
func TestTemplateBatchMemo_LeaderDeadlineDoesNotPoisonFollower(t *testing.T) {
	t.Run("ref flight different path", func(t *testing.T) {
		srv := &Server{}
		d := &reviewFixDoer{started: make(chan struct{}), release: make(chan struct{})}
		client := newReviewFixClient(d)
		cred := githubfetch.Credential{Kind: githubfetch.CredSecret, Token: "tok"}
		a := githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/t1"}
		b := githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/t2"}

		lctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()

		var fErr error
		var fRes githubfetch.ResolvedRef
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _, _ = srv.resolveTemplateGitHubRef(lctx, client, a, "u1", cred)
		}()
		<-d.started
		go func() {
			defer wg.Done()
			fRes, _, fErr = srv.resolveTemplateGitHubRef(context.Background(), client, b, "u2", cred)
		}()
		time.Sleep(180 * time.Millisecond)
		close(d.release)
		wg.Wait()

		require.NoError(t, fErr, "follower without deadline must not fail with leader's deadline")
		assert.Equal(t, strings.Repeat("a", 40), fRes.CommitSHA)
	})

	t.Run("ref flight same path (drift + reimport)", func(t *testing.T) {
		srv := &Server{}
		d := &reviewFixDoer{started: make(chan struct{}), release: make(chan struct{})}
		client := newReviewFixClient(d)
		cred := githubfetch.Credential{Kind: githubfetch.CredSecret, Token: "tok"}
		src := githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/t1"}

		lctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()

		var fErr error
		var fRes githubfetch.ResolvedRef
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _, _ = srv.resolveTemplateGitHubRef(lctx, client, src, "u1", cred)
		}()
		<-d.started
		go func() {
			defer wg.Done()
			fRes, _, fErr = srv.resolveTemplateGitHubRef(context.Background(), client, src, "u1", cred)
		}()
		time.Sleep(180 * time.Millisecond)
		close(d.release)
		wg.Wait()

		require.NoError(t, fErr, "same-path follower without deadline must not fail with leader's deadline")
		assert.Equal(t, strings.Repeat("a", 40), fRes.CommitSHA)
	})

	t.Run("tree flight", func(t *testing.T) {
		srv := &Server{}
		d := &reviewFixDoer{started: make(chan struct{}), release: make(chan struct{})}
		client := newReviewFixClient(d)
		cred := githubfetch.Credential{Kind: githubfetch.CredSecret, Token: "tok"}
		commit := strings.Repeat("a", 40)
		src := githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/t1"}

		lctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()

		var fErr error
		var fTree githubfetch.Tree
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = srv.listTemplateGitHubTree(lctx, client, src, commit, cred, githubfetch.ImportHostedLimits())
		}()
		<-d.started
		go func() {
			defer wg.Done()
			fTree, fErr = srv.listTemplateGitHubTree(context.Background(), client, src, commit, cred, githubfetch.ImportHostedLimits())
		}()
		time.Sleep(180 * time.Millisecond)
		close(d.release)
		wg.Wait()

		require.NoError(t, fErr, "tree follower without deadline must not fail with leader's deadline")
		assert.Equal(t, strings.Repeat("1", 40), fTree.TreeSHA)
	})
}

// Required 3: when a non-truncated root tree is fetched, a missing template
// folder returns a synthesized RepoAccessible KindNotFound without issuing a
// redundant per-path ListTree call and without purging the repo+scope memo.
func TestTemplateBatchMemo_MissingPathInCompleteRootTreeDoesNotPurgeRepoScope(t *testing.T) {
	srv := &Server{}
	d := &reviewFixDoer{}
	client := newReviewFixClient(d)
	cred := githubfetch.Credential{Kind: githubfetch.CredSecret, Token: "tok"}
	commit := strings.Repeat("a", 40)
	scope := cred.EffectiveScope()
	host := client.Endpoint().APIHost()
	okSrc := githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/t1"}
	refKey := newTemplateBatchRefKey(host, okSrc, scope)
	srv.templateBatch.putRef(refKey, templateBatchRefEntry{
		resolvedRef: "main",
		commitSHA:   commit,
		kind:        githubfetch.RefBranch,
	}, "path:templates/t1", srv.ghClockNow())

	if _, err := srv.listTemplateGitHubTree(context.Background(), client, okSrc, commit, cred, githubfetch.ImportHostedLimits()); err != nil {
		t.Fatalf("ok path: %v", err)
	}
	callsAfterOK := d.calls.Load()

	gone := okSrc
	gone.Path = "templates/gone"
	_, err := srv.listTemplateGitHubTree(context.Background(), client, gone, commit, cred, githubfetch.ImportHostedLimits())
	var ghe *githubfetch.Error
	require.ErrorAs(t, err, &ghe)
	assert.Equal(t, githubfetch.KindNotFound, ghe.Kind)
	assert.True(t, ghe.RepoAccessible, "missing folder in non-truncated root tree must set RepoAccessible=true")
	assert.Equal(t, callsAfterOK, d.calls.Load(), "must not issue a redundant per-path ListTree call when complete root tree is memoized")

	_, refHit := srv.templateBatch.lookupRefForBatch(refKey, "path:templates/t3", srv.ghClockNow())
	_, treeHit := srv.templateBatch.getTree(newTemplateBatchTreeKey(host, "acme", "repo", commit, scope), srv.ghClockNow())
	assert.True(t, refHit, "missing template folder must not purge repo-scope ref memo")
	assert.True(t, treeHit, "missing template folder must not purge repo-scope tree memo")
}

// Required 4: concurrent callers under distinct principals must NEVER share a
// singleflight (neither ref nor root-tree). Each caller must execute upstream
// with its own Authorization header and receive its own result.
func TestTemplateBatchMemo_SingleflightIsolatesPrincipals(t *testing.T) {
	credA := githubfetch.Credential{Kind: githubfetch.CredSecret, Token: "ghp_principal_alpha_111111"}
	credB := githubfetch.Credential{Kind: githubfetch.CredSecret, Token: "ghp_principal_bravo_222222"}
	authA := "Bearer " + credA.Token
	authB := "Bearer " + credB.Token
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	treeA := strings.Repeat("1", 40)
	treeB := strings.Repeat("2", 40)

	t.Run("root tree flight", func(t *testing.T) {
		srv := &Server{}
		d := &reviewFixDoer{
			started: make(chan struct{}),
			release: make(chan struct{}),
			byAuthTreeSHA: map[string]string{
				authA: treeA,
				authB: treeB,
			},
		}
		client := newReviewFixClient(d)
		src := githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/t1"}

		var gotA, gotB githubfetch.Tree
		var errA, errB error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			gotA, errA = srv.listTemplateGitHubTree(context.Background(), client, src, shaA, credA, githubfetch.ImportHostedLimits())
		}()
		<-d.started
		go func() {
			defer wg.Done()
			gotB, errB = srv.listTemplateGitHubTree(context.Background(), client, src, shaA, credB, githubfetch.ImportHostedLimits())
		}()
		time.Sleep(40 * time.Millisecond)
		close(d.release)
		wg.Wait()

		require.NoError(t, errA)
		require.NoError(t, errB)
		assert.Equal(t, int32(2), d.calls.Load(), "distinct principals must not coalesce into 1 tree flight")
		assert.Equal(t, treeA, gotA.TreeSHA, "principal A must receive its own tree")
		assert.Equal(t, treeB, gotB.TreeSHA, "principal B must receive its own tree")
		d.mu.Lock()
		headers := append([]string(nil), d.authHeaders...)
		d.mu.Unlock()
		assert.ElementsMatch(t, []string{authA, authB}, headers, "each principal must carry its own Authorization header")
	})

	t.Run("ref flight", func(t *testing.T) {
		srv := &Server{}
		d := &reviewFixDoer{
			started: make(chan struct{}),
			release: make(chan struct{}),
			byAuthCommitSHA: map[string]string{
				authA: shaA,
				authB: shaB,
			},
		}
		client := newReviewFixClient(d)
		src := githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/t1"}

		var gotA, gotB githubfetch.ResolvedRef
		var errA, errB error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			gotA, _, errA = srv.resolveTemplateGitHubRef(context.Background(), client, src, "u1", credA)
		}()
		<-d.started
		go func() {
			defer wg.Done()
			gotB, _, errB = srv.resolveTemplateGitHubRef(context.Background(), client, src, "u1", credB)
		}()
		time.Sleep(40 * time.Millisecond)
		close(d.release)
		wg.Wait()

		require.NoError(t, errA)
		require.NoError(t, errB)
		assert.Equal(t, int32(2), d.calls.Load(), "distinct principals must not coalesce into 1 ref flight")
		assert.Equal(t, shaA, gotA.CommitSHA, "principal A must receive its own commit SHA")
		assert.Equal(t, shaB, gotB.CommitSHA, "principal B must receive its own commit SHA")
		d.mu.Lock()
		headers := append([]string(nil), d.authHeaders...)
		d.mu.Unlock()
		assert.ElementsMatch(t, []string{authA, authB}, headers, "each principal must carry its own Authorization header")
	})
}

// Low 6 (bullet 1): repeat lookup of the same path misses until a fresh
// upstream flight calls putRef, which replaces the entry and resets seenPaths
// to {originPath} so the next batch of siblings can share the fresh validation.
func TestTemplateBatchMemo_RefSeenPathsResetOnReflight(t *testing.T) {
	var m templateBatchMemo
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	k := templateBatchRefKey{apiHost: "api.github.com", owner: "acme", repo: "r1", refSpec: "ref:main", scope: githubfetch.AnonScope}

	m.putRef(k, templateBatchRefEntry{resolvedRef: "main", commitSHA: strings.Repeat("a", 40)}, "path:t1", now)

	// Same path misses (forces conditional revalidation); sibling hits once then misses.
	_, hitSame := m.lookupRefForBatch(k, "path:t1", now)
	assert.False(t, hitSame, "origin path must miss to revalidate")
	_, hitSib1 := m.lookupRefForBatch(k, "path:t2", now)
	assert.True(t, hitSib1, "sibling path hits on first lookup")
	_, hitSib2 := m.lookupRefForBatch(k, "path:t2", now)
	assert.False(t, hitSib2, "sibling path misses on immediate repeat lookup")

	// A new upstream flight replaces the entry and resets seenPaths to {originPath}.
	m.putRef(k, templateBatchRefEntry{resolvedRef: "main", commitSHA: strings.Repeat("b", 40)}, "path:t1", now.Add(time.Second))
	got, hitSibAfterReflight := m.lookupRefForBatch(k, "path:t2", now.Add(2*time.Second))
	assert.True(t, hitSibAfterReflight, "sibling shares fresh validation after reflight")
	assert.Equal(t, strings.Repeat("b", 40), got.commitSHA)
}

// Low 6 (bullet 2): a RepoAccessible 404 on a previously memoized ref evicts
// that ref's memo entry so siblings do not receive the deleted ref's old
// commit, while a missing ambiguous sibling does not evict a different valid
// branch sharing the same first segment.
func TestTemplateBatchMemo_RepoAccessibleRef404EvictsMatchingRefMemo(t *testing.T) {
	t.Run("deleted memoized branch is evicted from ref memo", func(t *testing.T) {
		srv := &Server{}
		d := &reviewFixDoer{}
		client := newReviewFixClient(d)
		cred := githubfetch.Credential{Kind: githubfetch.CredSecret, Token: "tok"}
		src1 := githubfetch.Source{Owner: "acme", Repo: "repo", RefAmbiguous: []string{"main", "templates", "t1"}}
		src2 := githubfetch.Source{Owner: "acme", Repo: "repo", RefAmbiguous: []string{"main", "templates", "t2"}}

		// Populate ref memo for main.
		res, _, err := srv.resolveTemplateGitHubRef(context.Background(), client, src1, "u1", cred)
		require.NoError(t, err)
		assert.Equal(t, strings.Repeat("a", 40), res.CommitSHA)

		// Branch main is deleted (matching-refs returns 200 [] -> RepoAccessible 404).
		d.mu.Lock()
		d.emptyMatchRefs = true
		d.mu.Unlock()

		// src1 re-refreshes (bypasses seenPaths) and observes the 404.
		_, _, err = srv.resolveTemplateGitHubRef(context.Background(), client, src1, "u1", cred)
		var ghe *githubfetch.Error
		require.ErrorAs(t, err, &ghe)
		assert.Equal(t, githubfetch.KindNotFound, ghe.Kind)
		assert.True(t, ghe.RepoAccessible)

		// Sibling src2 must NOT be served the deleted branch's old commit from the memo.
		_, _, err2 := srv.resolveTemplateGitHubRef(context.Background(), client, src2, "u2", cred)
		require.Error(t, err2, "sibling must not receive stale memo hit after RepoAccessible 404 deleted the ref")
		assert.True(t, errors.As(err2, &ghe) && ghe.Kind == githubfetch.KindNotFound)
	})

	t.Run("missing ambiguous sibling does not evict valid branch sharing firstSeg", func(t *testing.T) {
		srv := &Server{}
		d := &reviewFixDoer{}
		client := newReviewFixClient(d)
		cred := githubfetch.Credential{Kind: githubfetch.CredSecret, Token: "tok"}
		valid1 := githubfetch.Source{Owner: "acme", Repo: "repo", RefAmbiguous: []string{"release", "v2", "t1"}}
		valid2 := githubfetch.Source{Owner: "acme", Repo: "repo", RefAmbiguous: []string{"release", "v2", "t2"}}
		gone := githubfetch.Source{Owner: "acme", Repo: "repo", RefAmbiguous: []string{"release", "gone", "t3"}}

		// Populate ref memo with release/v2.
		_, _, err := srv.resolveTemplateGitHubRef(context.Background(), client, valid1, "u1", cred)
		require.NoError(t, err)

		// Lookup of release/gone misses reconstructBatchRefHit and gets RepoAccessible 404.
		_, _, err = srv.resolveTemplateGitHubRef(context.Background(), client, gone, "u3", cred)
		var ghe *githubfetch.Error
		require.ErrorAs(t, err, &ghe)
		assert.Equal(t, githubfetch.KindNotFound, ghe.Kind)

		// Sibling valid2 on release/v2 must still hit the memo without an extra upstream call.
		callsBefore := d.calls.Load()
		res2, _, err2 := srv.resolveTemplateGitHubRef(context.Background(), client, valid2, "u2", cred)
		require.NoError(t, err2)
		assert.Equal(t, strings.Repeat("b", 40), res2.CommitSHA)
		assert.Equal(t, callsBefore, d.calls.Load(), "release/v2 memo entry must survive release/gone 404")
	})
}

// Nit 7 (bullet 2): an authoritative denial inside listTemplateGitHubTree's
// singleflight must purge the repo+scope memo (kills MUT=treepurge).
func TestTemplateBatchMemo_TreeFlightDenialPurgesRepoScope(t *testing.T) {
	srv := &Server{}
	d := &reviewFixDoer{forceTreeStatus: http.StatusForbidden}
	client := newReviewFixClient(d)
	cred := githubfetch.Credential{Kind: githubfetch.CredSecret, Token: "ghp_tree_denial_tok"}
	scope := cred.EffectiveScope()
	host := client.Endpoint().APIHost()
	commitA := strings.Repeat("a", 40)
	commitB := strings.Repeat("b", 40)
	src := githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/t1"}

	// Seed ref and commitA tree memo entries for (repo, scope).
	refKey := newTemplateBatchRefKey(host, src, scope)
	treeKeyA := newTemplateBatchTreeKey(host, "acme", "repo", commitA, scope)
	srv.templateBatch.putRef(refKey, templateBatchRefEntry{resolvedRef: "main", commitSHA: commitA, kind: githubfetch.RefBranch}, "path:templates/t1", srv.ghClockNow())
	srv.templateBatch.putTree(treeKeyA, templateBatchTreeEntry{estBytes: 128}, srv.ghClockNow())

	// Tree flight for commitB receives 403 Forbidden -> must purge repo+scope memo.
	_, err := srv.listTemplateGitHubTree(context.Background(), client, src, commitB, cred, githubfetch.ImportHostedLimits())
	var ghe *githubfetch.Error
	require.ErrorAs(t, err, &ghe)
	assert.Equal(t, githubfetch.KindForbidden, ghe.Kind)

	_, refHit := srv.templateBatch.lookupRefForBatch(refKey, "path:templates/t2", srv.ghClockNow())
	_, treeHit := srv.templateBatch.getTree(treeKeyA, srv.ghClockNow())
	assert.False(t, refHit, "tree-flight 403 must purge repo+scope ref memo")
	assert.False(t, treeHit, "tree-flight 403 must purge repo+scope tree memo")
}

type tagBranchDoer struct {
	started   chan struct{}
	release   chan struct{}
	once      sync.Once
	tagSHA    string
	branchSHA string
}

func (d *tagBranchDoer) Open(ctx context.Context, r githubfetch.Request) (*githubfetch.Response, error) {
	if d.started != nil && strings.Contains(r.URL, "/git/matching-refs/heads/rel") {
		d.once.Do(func() { close(d.started) })
		select {
		case <-d.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	js := func(st int, v any) (*githubfetch.Response, error) {
		b, _ := json.Marshal(v)
		return &githubfetch.Response{
			Status: st,
			Header: http.Header{"Content-Type": {"application/json"}},
			Body:   io.NopCloser(strings.NewReader(string(b))),
		}, nil
	}
	switch {
	case strings.Contains(r.URL, "/git/matching-refs/heads/rel"):
		return js(http.StatusOK, []map[string]any{
			{"ref": "refs/heads/rel/y", "object": map[string]any{"type": "commit", "sha": d.branchSHA}},
		})
	case strings.Contains(r.URL, "/git/matching-refs/tags/rel"):
		return js(http.StatusOK, []map[string]any{
			{"ref": "refs/tags/rel", "object": map[string]any{"type": "commit", "sha": d.tagSHA}},
		})
	default:
		return js(http.StatusNotFound, map[string]any{"message": "Not Found"})
	}
}

// Required 1 (r2): when a RefAmbiguous leader resolves to a tag (e.g. tag
// "rel"), a sibling sharing firstSeg (e.g. [rel, y, t2]) must NOT reuse the
// tag result because disambiguateRef checks branches before tags and a longer
// branch (rel/y) takes precedence over a shorter tag (rel).
func TestTemplateBatchMemo_AmbiguousTagDoesNotShadowSiblingBranch(t *testing.T) {
	tagSHA := strings.Repeat("a", 40)
	branchSHA := strings.Repeat("b", 40)
	cred := githubfetch.Credential{Kind: githubfetch.CredSecret, Token: "tok"}
	leaderSrc := githubfetch.Source{Owner: "acme", Repo: "repo", RefAmbiguous: []string{"rel", "x", "t1"}}
	followerSrc := githubfetch.Source{Owner: "acme", Repo: "repo", RefAmbiguous: []string{"rel", "y", "t2"}}

	t.Run("memo hit", func(t *testing.T) {
		srv := &Server{}
		client := newReviewFixClient(&tagBranchDoer{tagSHA: tagSHA, branchSHA: branchSHA})

		lRes, lSrc, err := srv.resolveTemplateGitHubRef(context.Background(), client, leaderSrc, "u1", cred)
		require.NoError(t, err)
		assert.Equal(t, "rel", lSrc.Ref)
		assert.Equal(t, "x/t1", lSrc.Path)
		assert.Equal(t, githubfetch.RefTag, lRes.Kind)
		assert.Equal(t, tagSHA, lRes.CommitSHA)

		fRes, fSrc, err := srv.resolveTemplateGitHubRef(context.Background(), client, followerSrc, "u2", cred)
		require.NoError(t, err)
		assert.Equal(t, "rel/y", fSrc.Ref, "follower must resolve to branch rel/y, not cached tag rel")
		assert.Equal(t, "t2", fSrc.Path)
		assert.Equal(t, githubfetch.RefBranch, fRes.Kind)
		assert.Equal(t, branchSHA, fRes.CommitSHA)
	})

	t.Run("coalesced follower", func(t *testing.T) {
		srv := &Server{}
		d := &tagBranchDoer{
			started:   make(chan struct{}),
			release:   make(chan struct{}),
			tagSHA:    tagSHA,
			branchSHA: branchSHA,
		}
		client := newReviewFixClient(d)

		var lRes, fRes githubfetch.ResolvedRef
		var lSrc, fSrc githubfetch.Source
		var lErr, fErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			lRes, lSrc, lErr = srv.resolveTemplateGitHubRef(context.Background(), client, leaderSrc, "u1", cred)
		}()
		<-d.started
		go func() {
			defer wg.Done()
			fRes, fSrc, fErr = srv.resolveTemplateGitHubRef(context.Background(), client, followerSrc, "u2", cred)
		}()
		time.Sleep(50 * time.Millisecond)
		close(d.release)
		wg.Wait()

		require.NoError(t, lErr)
		assert.Equal(t, "rel", lSrc.Ref)
		assert.Equal(t, "x/t1", lSrc.Path)
		assert.Equal(t, githubfetch.RefTag, lRes.Kind)
		assert.Equal(t, tagSHA, lRes.CommitSHA)

		require.NoError(t, fErr)
		assert.Equal(t, "rel/y", fSrc.Ref, "coalesced follower must resolve to branch rel/y, not leader's tag rel")
		assert.Equal(t, "t2", fSrc.Path)
		assert.Equal(t, githubfetch.RefBranch, fRes.Kind)
		assert.Equal(t, branchSHA, fRes.CommitSHA)
	})
}

// Consider 3 (r2): when root tree is truncated and listTemplateGitHubTree falls
// back to per-path ListTree, an authoritative denial (403) must purge the
// repo+scope ref and tree memo without disturbing other principal scopes.
func TestTemplateBatchMemo_TruncatedFallbackPerPathDenialPurgesRepoScope(t *testing.T) {
	srv := &Server{}
	d := &reviewFixDoer{
		truncateRootTree:       true,
		forcePerPathTreeStatus: http.StatusForbidden,
	}
	client := newReviewFixClient(d)
	credA := githubfetch.Credential{Kind: githubfetch.CredSecret, Token: "ghp_perpath_alpha_111111"}
	credB := githubfetch.Credential{Kind: githubfetch.CredSecret, Token: "ghp_perpath_bravo_222222"}
	scopeA := credA.EffectiveScope()
	scopeB := credB.EffectiveScope()
	host := client.Endpoint().APIHost()
	commitA := strings.Repeat("a", 40)
	commitB := strings.Repeat("b", 40)
	src := githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/t1"}

	now := srv.ghClockNow()
	refKeyA := newTemplateBatchRefKey(host, src, scopeA)
	refKeyB := newTemplateBatchRefKey(host, src, scopeB)
	treeKeyACommitA := newTemplateBatchTreeKey(host, "acme", "repo", commitA, scopeA)
	treeKeyACommitB := newTemplateBatchTreeKey(host, "acme", "repo", commitB, scopeA)
	treeKeyBCommitB := newTemplateBatchTreeKey(host, "acme", "repo", commitB, scopeB)

	srv.templateBatch.putRef(refKeyA, templateBatchRefEntry{resolvedRef: "main", commitSHA: commitA, kind: githubfetch.RefBranch}, "path:templates/t1", now)
	srv.templateBatch.putRef(refKeyB, templateBatchRefEntry{resolvedRef: "main", commitSHA: commitA, kind: githubfetch.RefBranch}, "path:templates/t1", now)
	srv.templateBatch.putTree(treeKeyACommitB, templateBatchTreeEntry{estBytes: 128}, now)
	srv.templateBatch.putTree(treeKeyBCommitB, templateBatchTreeEntry{estBytes: 128}, now)

	_, err := srv.listTemplateGitHubTree(context.Background(), client, src, commitA, credA, githubfetch.ImportHostedLimits())
	var ghe *githubfetch.Error
	require.ErrorAs(t, err, &ghe)
	assert.Equal(t, githubfetch.KindForbidden, ghe.Kind)

	_, refHitA := srv.templateBatch.lookupRefForBatch(refKeyA, "path:templates/t2", now)
	_, treeHitAA := srv.templateBatch.getTree(treeKeyACommitA, now)
	_, treeHitAB := srv.templateBatch.getTree(treeKeyACommitB, now)
	assert.False(t, refHitA, "per-path 403 after truncated root tree must purge repo+scope ref memo")
	assert.False(t, treeHitAA, "per-path 403 after truncated root tree must purge truncated root-tree memo")
	assert.False(t, treeHitAB, "per-path 403 after truncated root tree must purge other commit tree memos in same repo+scope")

	_, refHitB := srv.templateBatch.lookupRefForBatch(refKeyB, "path:templates/t2", now)
	_, treeHitBB := srv.templateBatch.getTree(treeKeyBCommitB, now)
	assert.True(t, refHitB, "other principal scope ref memo must survive")
	assert.True(t, treeHitBB, "other principal scope tree memo must survive")
}

// Consider 4 (r2): seenPaths stores fixed-size SHA-256 digests instead of raw
// caller path strings while preserving per-path dedup semantics and the
// templateBatchRefMaxSeenPaths cap.
func TestTemplateBatchMemo_SeenPathsStoresBoundedDigest(t *testing.T) {
	var m templateBatchMemo
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	k := templateBatchRefKey{apiHost: "api.github.com", owner: "acme", repo: "r1", refSpec: "ref:main", scope: githubfetch.AnonScope}

	longOrigin := "path:" + strings.Repeat("seg/", 1024) + "t1"
	longSibling := "path:" + strings.Repeat("seg/", 1024) + "t2"

	m.putRef(k, templateBatchRefEntry{resolvedRef: "main", commitSHA: strings.Repeat("a", 40)}, longOrigin, now)

	// Verify the stored key is the fixed-size SHA-256 digest of longOrigin.
	m.mu.Lock()
	elem := m.refItems[k]
	require.NotNil(t, elem)
	stored := elem.Value.(*templateBatchRefEntry)
	wantOriginDigest := templateBatchPathDigest(sha256.Sum256([]byte(longOrigin)))
	_, hasDigest := stored.seenPaths[wantOriginDigest]
	assert.True(t, hasDigest, "seenPaths must key on SHA-256 digest of origin path")
	assert.Len(t, stored.seenPaths, 1)
	m.mu.Unlock()

	// Origin misses; sibling hits once then misses.
	_, hitOrigin := m.lookupRefForBatch(k, longOrigin, now)
	assert.False(t, hitOrigin, "origin path must miss")
	_, hitSib1 := m.lookupRefForBatch(k, longSibling, now)
	assert.True(t, hitSib1, "distinct long sibling must hit once")
	_, hitSib2 := m.lookupRefForBatch(k, longSibling, now)
	assert.False(t, hitSib2, "repeat lookup of long sibling must miss")

	// Cap at templateBatchRefMaxSeenPaths is still enforced.
	for i := 0; i < templateBatchRefMaxSeenPaths+25; i++ {
		m.markRefSeenPath(k, fmt.Sprintf("path:bulk/%d", i))
	}
	m.mu.Lock()
	assert.Equal(t, templateBatchRefMaxSeenPaths, len(m.refItems[k].Value.(*templateBatchRefEntry).seenPaths))
	m.mu.Unlock()
}
