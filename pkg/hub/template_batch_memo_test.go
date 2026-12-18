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

//go:build !no_sqlite

package hub

import (
	"archive/tar"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type multiProjectSecretBackend struct {
	secret.SecretBackend
	byProject map[string]map[string]string
}

func (b *multiProjectSecretBackend) Get(_ context.Context, name, scope, scopeID string) (*secret.SecretWithValue, error) {
	if scope != secret.ScopeProject {
		return nil, store.ErrNotFound
	}
	vals, ok := b.byProject[scopeID]
	if !ok {
		return nil, store.ErrNotFound
	}
	val, ok := vals[name]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &secret.SecretWithValue{SecretMeta: secret.SecretMeta{Name: name}, Value: val}, nil
}

// batchMemoReimportDoer wraps fakeReimportGitHub to track ref calls, root tree
// calls, and per-path tree calls separately, with optional truncation and
// barrier/delay hooks for concurrency tests.
type batchMemoReimportDoer struct {
	mu               sync.Mutex
	inner            *fakeReimportGitHub
	etag             string
	truncateRootTree bool
	emptyMatchRefs   bool // return 200 [] for matching-refs
	forceRefStatus   int
	forceTreeStatus  int
	delayOnFirstRef  time.Duration
	delayOnFirstTree time.Duration

	refCalls         int
	rootTreeCalls    int
	subpathTreeCalls int
	treeURLs         []string
	authHeaders      []string
}

func (d *batchMemoReimportDoer) Open(ctx context.Context, r githubfetch.Request) (*githubfetch.Response, error) {
	isRef := strings.Contains(r.URL, "/git/matching-refs/") || strings.Contains(r.URL, "/commits/")
	isTree := strings.Contains(r.URL, "/git/trees/")
	isRootTree := isTree && !strings.Contains(r.URL[strings.Index(r.URL, "/git/trees/")+len("/git/trees/"):], ":")

	d.mu.Lock()
	etag := d.etag
	truncateRoot := d.truncateRootTree
	emptyMatch := d.emptyMatchRefs
	forceRef := d.forceRefStatus
	forceTree := d.forceTreeStatus
	var sleepDur time.Duration
	if isRef {
		d.refCalls++
		if d.refCalls == 1 && d.delayOnFirstRef > 0 {
			sleepDur = d.delayOnFirstRef
		}
		d.authHeaders = append(d.authHeaders, r.Authorization)
	}
	if isTree {
		d.treeURLs = append(d.treeURLs, r.URL)
		if isRootTree {
			d.rootTreeCalls++
			if d.rootTreeCalls == 1 && d.delayOnFirstTree > 0 {
				sleepDur = d.delayOnFirstTree
			}
		} else {
			d.subpathTreeCalls++
		}
	}
	d.mu.Unlock()

	if sleepDur > 0 {
		select {
		case <-time.After(sleepDur):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if isRef {
		if forceRef != 0 {
			return &githubfetch.Response{
				Status: forceRef,
				Header: http.Header{},
				Body:   io.NopCloser(strings.NewReader(`{"message":"forced"}`)),
			}, nil
		}
		if emptyMatch && strings.Contains(r.URL, "/git/matching-refs/") {
			return &githubfetch.Response{
				Status: http.StatusOK,
				Header: http.Header{"Content-Type": {"application/json"}},
				Body:   io.NopCloser(strings.NewReader(`[]`)),
			}, nil
		}
		if etag != "" && r.Header != nil && r.Header.Get("If-None-Match") == etag {
			return &githubfetch.Response{
				Status: http.StatusNotModified,
				Header: http.Header{"Etag": {etag}},
				Body:   io.NopCloser(strings.NewReader("")),
			}, nil
		}
	}

	if isTree {
		if forceTree != 0 {
			return &githubfetch.Response{
				Status: forceTree,
				Header: http.Header{},
				Body:   io.NopCloser(strings.NewReader(`{"message":"forced"}`)),
			}, nil
		}
		if isRootTree && truncateRoot {
			b, _ := json.Marshal(map[string]any{
				"sha":       strings.Repeat("9", 40),
				"truncated": true,
				"tree":      []map[string]any{},
			})
			return &githubfetch.Response{
				Status: http.StatusOK,
				Header: http.Header{"Content-Type": {"application/json"}},
				Body:   io.NopCloser(strings.NewReader(string(b))),
			}, nil
		}
	}

	resp, err := d.inner.Open(ctx, r)
	if err != nil {
		return nil, err
	}
	if isRef && etag != "" && resp.Status == http.StatusOK {
		if resp.Header == nil {
			resp.Header = http.Header{}
		}
		resp.Header.Set("ETag", etag)
	}
	return resp, nil
}

func (d *batchMemoReimportDoer) stats() (refCalls, rootTreeCalls, subpathTreeCalls int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.refCalls, d.rootTreeCalls, d.subpathTreeCalls
}

func buildMultiTemplateTarGz(t *testing.T, commitSHA string, count int, suffix string) []byte {
	t.Helper()
	entries := []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitSHA},
	}
	for i := 1; i <= count; i++ {
		name := fmt.Sprintf("t%d", i)
		entries = append(entries,
			tarEntry{
				name: fmt.Sprintf("repo-main/templates/%s/scion-agent.yaml", name),
				body: fmt.Sprintf("schema_version: \"1\"\ndefault_harness_config: claude\n# %s-%s\n", name, suffix),
			},
			tarEntry{
				name: fmt.Sprintf("repo-main/templates/%s/README.md", name),
				body: fmt.Sprintf("template %s %s", name, suffix),
			},
		)
	}
	return buildTarGz(t, entries)
}

func TestTemplateBatchMemo_ConcurrentReimportSharesRefAndRootTree(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	srv.ghNow = func() time.Time { return now }
	srv.ghRandFloat64 = func() float64 { return 0.5 }

	ctx := context.Background()
	admin := newReimportAdmin(t, s)

	const (
		numTemplates = 8
		commitA      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)
	// Allow all 8 concurrent reimports through the hub-wide fetch gate so this
	// test exercises ref/root-tree batch memoization at full concurrency.
	srv.config.ImportFetchMaxConcurrent = numTemplates

	tmpls := make([]*store.Template, numTemplates)
	for i := 0; i < numTemplates; i++ {
		name := fmt.Sprintf("t%d", i+1)
		sourceURL := reimportTestSource + "/" + name
		tmpls[i] = createReimportTemplate(t, s, fmt.Sprintf("tmpl-batch-conc-%d", i+1), name, store.TemplateScopeGlobal, "", sourceURL)
	}

	inner := &fakeReimportGitHub{}
	inner.setCommitBody(commitA, buildMultiTemplateTarGz(t, commitA, numTemplates, "v1"))
	doer := &batchMemoReimportDoer{
		inner:            inner,
		etag:             `"etag-a"`,
		delayOnFirstRef:  30 * time.Millisecond,
		delayOnFirstTree: 30 * time.Millisecond,
	}
	srv.templateGitHubClient = newETagReimportClient(doer)

	// Launch 8 concurrent reimports for 8 templates in the same repo/ref.
	var wg sync.WaitGroup
	errs := make([]error, numTemplates)
	codes := make([]int, numTemplates)
	for i := 0; i < numTemplates; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpls[idx].ID+"/reimport", nil)
			codes[idx] = rec.Code
			if rec.Code != http.StatusOK {
				errs[idx] = fmt.Errorf("status %d: %s", rec.Code, rec.Body.String())
			}
		}(i)
	}
	wg.Wait()

	for i := 0; i < numTemplates; i++ {
		require.NoError(t, errs[i], "template %d reimport failed", i+1)
		assert.Equal(t, http.StatusOK, codes[i])
		got, err := s.GetTemplate(ctx, tmpls[i].ID)
		require.NoError(t, err)
		assert.Equal(t, commitA, got.SourceCommit)
		assert.NotEmpty(t, got.ContentHash)
	}

	refCalls, rootTreeCalls, subpathTreeCalls := doer.stats()
	assert.Equal(t, 1, refCalls, "8 concurrent reimports in same repo/ref must share 1 ResolveRef call")
	assert.Equal(t, 1, rootTreeCalls, "8 concurrent reimports in same repo/commit must share 1 root ListTree call")
	assert.Equal(t, 0, subpathTreeCalls, "all 8 subpaths must be sliced from root tree memo")
}

func TestTemplateBatchMemo_SequentialBatchAndTTLExpiry(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	var clockMu sync.Mutex
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	srv.ghNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	srv.ghRandFloat64 = func() float64 { return 0.5 }

	ctx := context.Background()
	admin := newReimportAdmin(t, s)

	const (
		numTemplates = 4
		commitA      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		commitB      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	tmpls := make([]*store.Template, numTemplates)
	for i := 0; i < numTemplates; i++ {
		name := fmt.Sprintf("t%d", i+1)
		tmpls[i] = createReimportTemplate(t, s, fmt.Sprintf("tmpl-batch-seq-%d", i+1), name, store.TemplateScopeGlobal, "", reimportTestSource+"/"+name)
	}

	inner := &fakeReimportGitHub{}
	inner.setCommitBody(commitA, buildMultiTemplateTarGz(t, commitA, numTemplates, "v1"))
	doer := &batchMemoReimportDoer{inner: inner, etag: `"etag-a"`}
	srv.templateGitHubClient = newETagReimportClient(doer)

	// Sequential batch across t1..t4 (like CLI `templates update --all`):
	// 1 ref call + 1 root tree call total.
	for _, tmpl := range tmpls {
		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	refCalls, rootTreeCalls, subpathTreeCalls := doer.stats()
	assert.Equal(t, 1, refCalls, "sequential batch of distinct templates must share 1 ref call")
	assert.Equal(t, 1, rootTreeCalls, "sequential batch must share 1 root tree call")
	assert.Equal(t, 0, subpathTreeCalls)

	// Advance fake clock past memo TTL and advance upstream to commitB.
	clockMu.Lock()
	now = now.Add(templateBatchMemoTTL + 5*time.Second)
	clockMu.Unlock()
	inner.setCommitBody(commitB, buildMultiTemplateTarGz(t, commitB, numTemplates, "v2"))
	doer.mu.Lock()
	doer.etag = `"etag-b"`
	doer.mu.Unlock()

	for _, tmpl := range tmpls {
		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, commitB, got.SourceCommit)
	}

	// Second batch after TTL expiry: +1 ref call, +2 root tree calls (commitB + prevCommit commitA).
	refCalls2, rootTreeCalls2, subpathTreeCalls2 := doer.stats()
	assert.Equal(t, 2, refCalls2, "after TTL expiry, next batch re-queries ref once")
	assert.Equal(t, 3, rootTreeCalls2, "after TTL expiry, commitB and prevCommit commitA each fetched once across all 4 templates")
	assert.Equal(t, 0, subpathTreeCalls2)
}

func TestTemplateBatchMemo_TruncatedRootTreeFallsBackToPerPathListTree(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	ctx := context.Background()
	admin := newReimportAdmin(t, s)

	const commitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tmpls := make([]*store.Template, 3)
	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("t%d", i+1)
		tmpls[i] = createReimportTemplate(t, s, fmt.Sprintf("tmpl-trunc-%d", i+1), name, store.TemplateScopeGlobal, "", reimportTestSource+"/"+name)
	}

	inner := &fakeReimportGitHub{}
	inner.setCommitBody(commitA, buildMultiTemplateTarGz(t, commitA, 3, "v1"))
	doer := &batchMemoReimportDoer{
		inner:            inner,
		etag:             `"etag-trunc"`,
		truncateRootTree: true,
	}
	srv.templateGitHubClient = newETagReimportClient(doer)

	for _, tmpl := range tmpls {
		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, commitA, got.SourceCommit)
	}

	refCalls, rootTreeCalls, subpathTreeCalls := doer.stats()
	assert.Equal(t, 1, refCalls)
	assert.Equal(t, 1, rootTreeCalls, "truncated root tree result must be memoized so later templates skip straight to per-path ListTree")
	assert.Equal(t, 3, subpathTreeCalls, "all 3 templates must fall back to per-path ListTree when root tree is truncated")
}

func TestTemplateBatchMemo_PrincipalIsolationAndDenialPurge(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	ctx := context.Background()
	admin := newReimportAdmin(t, s)

	// Two projects with distinct GitHub tokens -> distinct credential scopes.
	projA := &store.Project{ID: tid("proj-memo-a"), Name: "Memo A", Slug: "memo-a", GitRemote: "github.com/acme/repo"}
	projB := &store.Project{ID: tid("proj-memo-b"), Name: "Memo B", Slug: "memo-b", GitRemote: "github.com/acme/repo"}
	require.NoError(t, s.CreateProject(ctx, projA))
	require.NoError(t, s.CreateProject(ctx, projB))
	srv.SetSecretBackend(&multiProjectSecretBackend{
		byProject: map[string]map[string]string{
			projA.ID: {"GITHUB_TOKEN": "ghp_memo_token_alpha_1111111111"},
			projB.ID: {"GITHUB_TOKEN": "ghp_memo_token_bravo_2222222222"},
		},
	})

	tmplA1 := createReimportTemplate(t, s, "tmpl-iso-a1", "t1", store.TemplateScopeProject, projA.ID, reimportTestSource+"/t1")
	tmplA2 := createReimportTemplate(t, s, "tmpl-iso-a2", "t2", store.TemplateScopeProject, projA.ID, reimportTestSource+"/t2")
	tmplAGone := createReimportTemplate(t, s, "tmpl-iso-a-gone", "gone-tmpl", store.TemplateScopeProject, projA.ID, "https://github.com/acme/repo/tree/deleted-branch/templates/gone-tmpl")
	tmplB1 := createReimportTemplate(t, s, "tmpl-iso-b1", "t1", store.TemplateScopeProject, projB.ID, reimportTestSource+"/t1")
	tmplB2 := createReimportTemplate(t, s, "tmpl-iso-b2", "t2", store.TemplateScopeProject, projB.ID, reimportTestSource+"/t2")

	const commitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	inner := &fakeReimportGitHub{}
	inner.setCommitBody(commitA, buildMultiTemplateTarGz(t, commitA, 4, "v1"))
	doer := &batchMemoReimportDoer{inner: inner, etag: `"etag-priv"`}
	srv.templateGitHubClient = newETagReimportClient(doer)

	// 1. Project A reimports t1 -> populates ref & root-tree memo under Scope A.
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplA1.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	ref1, tree1, _ := doer.stats()
	assert.Equal(t, 1, ref1)
	assert.Equal(t, 1, tree1)

	// 2. Project B reimports t1 -> MUST NOT share Scope A's ref or root-tree memo!
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplB1.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	ref2, tree2, _ := doer.stats()
	assert.Equal(t, 2, ref2, "principal B must not reuse principal A's ref memo")
	assert.Equal(t, 2, tree2, "principal B must not reuse principal A's root-tree memo")

	// 3. Synthesized missing-ref 404 (matching-refs returns 200 [], RepoAccessible=true)
	// on Project A must NOT purge Project A's valid main ref or root-tree memo.
	doer.mu.Lock()
	doer.emptyMatchRefs = true
	doer.mu.Unlock()
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplAGone.ID+"/reimport", nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	doer.mu.Lock()
	doer.emptyMatchRefs = false
	doer.mu.Unlock()

	refBeforeA2, treeBeforeA2, _ := doer.stats()
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplA2.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	refAfterA2, treeAfterA2, _ := doer.stats()
	assert.Equal(t, refBeforeA2, refAfterA2, "synthesized missing-ref 404 must not purge valid ref memo for same repo/scope")
	assert.Equal(t, treeBeforeA2, treeAfterA2, "synthesized missing-ref 404 must not purge valid root-tree memo for same repo/scope")

	// 4. Authoritative 403 denial on Project A purges Project A's memo without purging Project B's.
	doer.mu.Lock()
	doer.forceRefStatus = http.StatusForbidden
	doer.mu.Unlock()
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplA1.ID+"/reimport", nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	doer.mu.Lock()
	doer.forceRefStatus = 0
	doer.mu.Unlock()

	// Project B's memo must still be warm when B reimports t2 (0 new ref or tree calls).
	refBeforeB2, treeBeforeB2, _ := doer.stats()
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplB2.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	refAfterB2, treeAfterB2, _ := doer.stats()
	assert.Equal(t, refBeforeB2, refAfterB2, "Scope A denial must not purge Scope B ref memo")
	assert.Equal(t, treeBeforeB2, treeAfterB2, "Scope A denial must not purge Scope B root-tree memo")

	// Project A's memo was purged, so reimporting a fresh template t3 under Scope A must re-fetch ref + root tree.
	tmplA3 := createReimportTemplate(t, s, "tmpl-iso-a3", "t3", store.TemplateScopeProject, projA.ID, reimportTestSource+"/t3")
	refBeforeA3, treeBeforeA3, _ := doer.stats()
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplA3.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	refAfterA3, treeAfterA3, _ := doer.stats()
	assert.Equal(t, refBeforeA3+1, refAfterA3, "Scope A ref memo must be purged after 403")
	assert.Equal(t, treeBeforeA3+1, treeAfterA3, "Scope A root-tree memo must be purged after 403")

	// 5. Upstream 404 (RepoAccessible=false, e.g. revoked token on private repo) on Scope A
	// MUST purge Scope A's ref and root-tree memo. Reimport tmplA3 (already in seenPaths)
	// so it hits upstream and receives the forced 404.
	doer.mu.Lock()
	doer.forceRefStatus = http.StatusNotFound
	doer.mu.Unlock()
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplA3.ID+"/reimport", nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	doer.mu.Lock()
	doer.forceRefStatus = 0
	doer.mu.Unlock()

	tmplA4 := createReimportTemplate(t, s, "tmpl-iso-a4", "t4", store.TemplateScopeProject, projA.ID, reimportTestSource+"/t4")
	refBeforeA4, treeBeforeA4, _ := doer.stats()
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplA4.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	refAfterA4, treeAfterA4, _ := doer.stats()
	assert.Equal(t, refBeforeA4+1, refAfterA4, "Scope A ref memo must be purged after non-RepoAccessible 404")
	assert.Equal(t, treeBeforeA4+1, treeAfterA4, "Scope A root-tree memo must be purged after non-RepoAccessible 404")
}

func TestTemplateBatchMemo_DriftUsesCachedRootTree(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	srv.ghNow = func() time.Time { return now }
	srv.ghRandFloat64 = func() float64 { return 0.5 }
	srv.templateDrift.now = func() time.Time { return now }
	ctx := context.Background()

	const (
		commitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		commitB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	proj := &store.Project{ID: tid("proj-drift-memo"), Name: "Drift Memo", Slug: "drift-memo", GitRemote: "github.com/acme/repo"}
	require.NoError(t, s.CreateProject(ctx, proj))
	tmpl := createReimportTemplate(t, s, "tmpl-drift-memo", "t1", store.TemplateScopeProject, proj.ID, reimportTestSource+"/t1")
	tmpl.SourceCommit = commitA

	// Pre-populate root-tree memo for commitA and commitB under AnonScope.
	inner := &fakeReimportGitHub{}
	inner.setCommitBody(commitA, buildMultiTemplateTarGz(t, commitA, 2, "v1"))
	inner.setCommitBody(commitB, buildMultiTemplateTarGz(t, commitB, 2, "v2"))
	doer := &batchMemoReimportDoer{inner: inner, etag: `"etag-drift"`}
	client := newETagReimportClient(doer)
	srv.templateDrift.client = client

	src := githubfetch.Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/t1"}
	rtA, err := client.ListRootTree(ctx, src, commitA, githubfetch.Credential{})
	require.NoError(t, err)
	rtB, err := client.ListRootTree(ctx, src, commitB, githubfetch.Credential{})
	require.NoError(t, err)

	apiHost := client.Endpoint().APIHost()
	kA := newTemplateBatchTreeKey(apiHost, "acme", "repo", commitA, githubfetch.AnonScope)
	kB := newTemplateBatchTreeKey(apiHost, "acme", "repo", commitB, githubfetch.AnonScope)
	srv.templateBatch.putTree(kA, templateBatchTreeEntry{key: kA, rootTree: rtA, estBytes: rtA.EstimatedBytes()}, now)
	srv.templateBatch.putTree(kB, templateBatchTreeEntry{key: kB, rootTree: rtB, estBytes: rtB.EstimatedBytes()}, now)

	_, rootBefore, subBefore := doer.stats()

	fetcher := githubfetch.NewFetcher(client)
	parsed, err := fetcher.ParseWebURL(tmpl.SourceURL)
	require.NoError(t, err)
	warning := srv.checkTemplateDrift(ctx, proj, tmpl, &templateDriftTarget{fetcher: fetcher, src: parsed, sourceCommit: commitA}, "agent-1")
	assert.Contains(t, warning, "may be out of date", "drift warning should fire when folder tree SHA differs between commitA and commitB")

	_, rootAfter, subAfter := doer.stats()
	assert.Equal(t, rootBefore, rootAfter, "drift must not re-fetch root tree when already memoized")
	assert.Equal(t, subBefore, subAfter, "drift must not call ListTreeShallow when root tree memo has both commits")
}
