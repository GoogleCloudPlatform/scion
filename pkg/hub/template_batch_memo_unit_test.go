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
	"encoding/json"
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
