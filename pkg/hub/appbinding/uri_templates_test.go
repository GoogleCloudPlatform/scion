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
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // git blob object IDs are SHA-1
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
)

type fakeGHServer struct {
	mu           sync.Mutex
	defaultBr    string
	refs         map[string]string            // "heads/<ref>" or "tags/<ref>" -> 40-hex sha
	filesBySHA   map[string]map[string][]byte // commitSHA -> repo-relative path -> content
	requireToken string                       // if non-empty, requires "Bearer " + requireToken
	forceStatus  int
	resolveCalls atomic.Int32
	treeCalls    atomic.Int32
	rawCalls     atomic.Int32
}

type testGHDoer struct {
	client *http.Client
}

func (d *testGHDoer) Open(ctx context.Context, r githubfetch.Request) (*githubfetch.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
	if err != nil {
		return nil, err
	}
	if r.Authorization != "" {
		req.Header.Set("Authorization", r.Authorization)
	}
	for k, vals := range r.Header {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	return &githubfetch.Response{Status: resp.StatusCode, Header: resp.Header, Body: resp.Body}, nil
}

func (f *fakeGHServer) newClient(t *testing.T) *githubfetch.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		forceStatus := f.forceStatus
		reqToken := f.requireToken
		defaultBr := f.defaultBr
		if defaultBr == "" {
			defaultBr = "main"
		}
		refs := make(map[string]string, len(f.refs))
		for k, v := range f.refs {
			refs[k] = v
		}
		filesBySHA := f.filesBySHA
		f.mu.Unlock()

		if forceStatus != 0 {
			if forceStatus == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "30")
			}
			w.WriteHeader(forceStatus)
			return
		}
		if reqToken != "" && r.Header.Get("Authorization") != "Bearer "+reqToken {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/info/refs"):
			// Force fallback to REST so counts are deterministic.
			w.WriteHeader(http.StatusNotFound)
			return

		case strings.HasPrefix(p, "/repos/") && strings.Count(strings.TrimPrefix(p, "/repos/"), "/") == 1:
			// GET /repos/{owner}/{repo}
			f.resolveCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": defaultBr})
			return

		case strings.Contains(p, "/git/matching-refs/"):
			f.resolveCalls.Add(1)
			_, rest, _ := strings.Cut(p, "/git/matching-refs/")
			var out []map[string]any
			for refName, sha := range refs {
				if refName == rest || strings.HasPrefix(refName, rest+"/") {
					out = append(out, map[string]any{
						"ref":    "refs/" + refName,
						"object": map[string]string{"sha": sha, "type": "commit"},
					})
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
			return

		case strings.Contains(p, "/commits/"):
			f.resolveCalls.Add(1)
			_, refEsc, _ := strings.Cut(p, "/commits/")
			ref, _ := url.PathUnescape(refEsc)
			sha := refs["heads/"+ref]
			if sha == "" {
				sha = refs["tags/"+ref]
			}
			if sha == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(sha))
			return

		case strings.Contains(p, "/git/trees/"):
			f.treeCalls.Add(1)
			_, treeish, _ := strings.Cut(p, "/git/trees/")
			sha, subPath, _ := strings.Cut(treeish, ":")
			subPath = strings.Trim(subPath, "/")
			files := filesBySHA[sha]
			if files == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			type treeEntry struct {
				Path string `json:"path"`
				Mode string `json:"mode"`
				Type string `json:"type"`
				SHA  string `json:"sha"`
				Size int64  `json:"size"`
			}
			var entries []treeEntry
			for rel, data := range files {
				entryPath := rel
				if subPath != "" {
					if !strings.HasPrefix(rel, subPath+"/") {
						continue
					}
					entryPath = strings.TrimPrefix(rel, subPath+"/")
				}
				hdr := fmt.Sprintf("blob %d\x00", len(data))
				h := sha1.New() //nolint:gosec
				_, _ = h.Write([]byte(hdr))
				_, _ = h.Write(data)
				entries = append(entries, treeEntry{
					Path: entryPath,
					Mode: "100644",
					Type: "blob",
					SHA:  hex.EncodeToString(h.Sum(nil)),
					Size: int64(len(data)),
				})
			}
			if len(entries) == 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha":       sha,
				"tree":      entries,
				"truncated": false,
			})
			return

		case strings.HasPrefix(p, "/raw/"):
			f.rawCalls.Add(1)
			// /raw/{owner}/{repo}/{sha}/{path...}
			parts := strings.SplitN(strings.TrimPrefix(p, "/raw/"), "/", 4)
			if len(parts) < 4 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			sha := parts[2]
			rel := parts[3]
			data, ok := filesBySHA[sha][rel]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	return githubfetch.New(githubfetch.Options{
		Endpoint: githubfetch.Endpoint{
			WebHost:  srv.URL,
			APIBase:  srv.URL,
			RawBase:  srv.URL + "/raw",
			Codeload: srv.URL,
		},
		Doer:       &testGHDoer{client: srv.Client()},
		Cooldown:   githubfetch.NewCooldown(nil),
		MaxRetries: 0,
	})
}

func writeTestAppDir(t *testing.T, manifestYAML string, extraFiles map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "scion-project.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	for rel, data := range extraFiles {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestResolveAndStageURITemplates_ShortCircuitNoURIs(t *testing.T) {
	appDir := writeTestAppDir(t, `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: local-only
  version: 1.0.0
application:
  mountName: local-only
templates:
  - slug: worker
    path: templates/worker
`, map[string][]byte{
		"templates/worker/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	})

	rawBundle, rawIdx, err := projectbundle.ReadSourceDir(appDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = rawBundle.Close() }()

	res, err := ResolveAndStageURITemplates(context.Background(), appDir, rawBundle, rawIdx, URITemplateResolveOptions{
		// Nil client proves zero network calls or client access occur.
	})
	if err != nil {
		t.Fatalf("ResolveAndStageURITemplates: %v", err)
	}
	defer res.Cleanup()

	if res.Bundle != rawBundle {
		t.Fatalf("expected short-circuit to return original bundle without staging")
	}
	if len(res.ResolvedTemplates) != 0 {
		t.Fatalf("expected 0 ResolvedTemplates, got %d", len(res.ResolvedTemplates))
	}
}

func TestResolveAndStageURITemplates_PinnedSHASkipsResolveRef(t *testing.T) {
	const sha = "1111111111111111111111111111111111111111"
	gh := &fakeGHServer{
		filesBySHA: map[string]map[string][]byte{
			sha: {
				"roles/reviewer/scion-agent.yaml": []byte("default_harness_config: claude\n"),
				"roles/reviewer/system-prompt.md": []byte("You review code.\n"),
			},
		},
	}

	appDir := writeTestAppDir(t, fmt.Sprintf(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: pinned-app
  version: 1.0.0
application:
  mountName: pinned-app
templates:
  - slug: reviewer
    uri: gh://acme/shared/roles/reviewer@%s
`, sha), nil)

	rawBundle, rawIdx, err := projectbundle.ReadSourceDir(appDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = rawBundle.Close() }()

	var gateAcquired, gateReleased atomic.Bool
	res, err := ResolveAndStageURITemplates(context.Background(), appDir, rawBundle, rawIdx, URITemplateResolveOptions{
		Client: gh.newClient(t),
		AcquireFetchGate: func(ctx context.Context) (func(), error) {
			gateAcquired.Store(true)
			return func() { gateReleased.Store(true) }, nil
		},
	})
	if err != nil {
		t.Fatalf("ResolveAndStageURITemplates: %v", err)
	}
	defer res.Cleanup()

	if !gateAcquired.Load() || !gateReleased.Load() {
		t.Fatalf("expected fetch gate acquired and released: acquired=%v released=%v", gateAcquired.Load(), gateReleased.Load())
	}
	if got := gh.resolveCalls.Load(); got != 0 {
		t.Fatalf("pinned 40-hex SHA should skip ResolveRef, got %d resolve calls", got)
	}
	if len(res.ResolvedTemplates) != 1 {
		t.Fatalf("expected 1 resolved template, got %d", len(res.ResolvedTemplates))
	}
	rt := res.ResolvedTemplates[0]
	if rt.Slug != "reviewer" || rt.Commit != sha || rt.URI != "gh://acme/shared/roles/reviewer@"+sha || rt.ContentHash == "" {
		t.Fatalf("unexpected ResolvedTemplate: %+v", rt)
	}

	// Verify appDir was NOT mutated (no templates/reviewer created in appDir).
	if _, err := os.Stat(filepath.Join(appDir, "templates", "reviewer")); !os.IsNotExist(err) {
		t.Fatalf("appDir must never be mutated, stat err = %v", err)
	}

	// Verify staged bundle has the materialized template files.
	data, err := res.Bundle.ReadFile("templates/reviewer/system-prompt.md")
	if err != nil {
		t.Fatalf("staged Bundle.ReadFile: %v", err)
	}
	if string(data) != "You review code.\n" {
		t.Fatalf("unexpected materialized content: %q", string(data))
	}
}

func TestResolveAndStageURITemplates_SlashedRefDedupAcrossGHAndHTTPS(t *testing.T) {
	const sha = "2222222222222222222222222222222222222222"
	gh := &fakeGHServer{
		refs: map[string]string{
			"heads/release/v1": sha,
		},
		filesBySHA: map[string]map[string][]byte{
			sha: {
				"templates/reviewer/scion-agent.yaml": []byte("default_harness_config: claude\n"),
			},
		},
	}

	appDir := writeTestAppDir(t, `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: dedup-app
  version: 1.0.0
application:
  mountName: dedup-app
templates:
  - slug: rev-a
    uri: gh://acme/shared/templates/reviewer@release/v1
  - slug: rev-b
    uri: https://github.com/acme/shared/tree/release/v1/templates/reviewer
`, nil)

	rawBundle, rawIdx, err := projectbundle.ReadSourceDir(appDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = rawBundle.Close() }()

	res, err := ResolveAndStageURITemplates(context.Background(), appDir, rawBundle, rawIdx, URITemplateResolveOptions{
		Client: gh.newClient(t),
	})
	if err != nil {
		t.Fatalf("ResolveAndStageURITemplates: %v", err)
	}
	defer res.Cleanup()

	// Both URIs resolve to (acme, shared, sha, templates/reviewer), so FetchFolder
	// (and thus git/trees) must be called ONLY ONCE.
	if got := gh.treeCalls.Load(); got != 1 {
		t.Fatalf("expected 1 deduplicated tree fetch across gh:// and https://, got %d", got)
	}
	if len(res.ResolvedTemplates) != 2 {
		t.Fatalf("expected 2 ResolvedTemplates, got %d", len(res.ResolvedTemplates))
	}
	if res.ResolvedTemplates[0].Commit != sha || res.ResolvedTemplates[1].Commit != sha {
		t.Fatalf("expected both resolved to %s, got %+v", sha, res.ResolvedTemplates)
	}
	if res.ResolvedTemplates[0].ContentHash != res.ResolvedTemplates[1].ContentHash {
		t.Fatalf("expected identical ContentHash for deduped templates")
	}
}

func TestResolveAndStageURITemplates_FanOutCapAndPolicyCheck(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: fanout-app
  version: 1.0.0
application:
  mountName: fanout-app
templates:
`)
	for i := 0; i <= MaxExternalTemplateURIs; i++ {
		fmt.Fprintf(&sb, "  - slug: t-%02d\n    uri: gh://acme/shared/templates/t-%02d@v1\n", i, i)
	}

	appDir := writeTestAppDir(t, sb.String(), nil)
	rawBundle, rawIdx, err := projectbundle.ReadSourceDir(appDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = rawBundle.Close() }()

	_, err = ResolveAndStageURITemplates(context.Background(), appDir, rawBundle, rawIdx, URITemplateResolveOptions{})
	if err == nil || !strings.Contains(err.Error(), "maximum") {
		t.Fatalf("expected fan-out cap error, got %v", err)
	}

	// Import source policy refusal must fail before any network call.
	appDir2 := writeTestAppDir(t, `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: policy-app
  version: 1.0.0
application:
  mountName: policy-app
templates:
  - slug: rev
    uri: gh://acme/shared/templates/rev@v1
`, nil)
	b2, idx2, err := projectbundle.ReadSourceDir(appDir2, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = b2.Close() }()

	policyErr := errors.New("import source blocked by policy")
	_, err = ResolveAndStageURITemplates(context.Background(), appDir2, b2, idx2, URITemplateResolveOptions{
		CheckImportSource: func(sourceURL string) error {
			return policyErr
		},
	})
	if !errors.Is(err, policyErr) {
		t.Fatalf("expected policy error, got %v", err)
	}
}

func TestResolveAndStageURITemplates_PerTemplateFileSizeCapAndErrorMapping(t *testing.T) {
	const sha = "3333333333333333333333333333333333333333"
	oversized := make([]byte, projectbundle.HostedLimits().MaxTemplateFileBytes+1)
	gh := &fakeGHServer{
		filesBySHA: map[string]map[string][]byte{
			sha: {
				"roles/big/scion-agent.yaml": oversized,
			},
		},
	}

	appDir := writeTestAppDir(t, fmt.Sprintf(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: big-app
  version: 1.0.0
application:
  mountName: big-app
templates:
  - slug: big
    uri: gh://acme/shared/roles/big@%s
`, sha), nil)

	rawBundle, rawIdx, err := projectbundle.ReadSourceDir(appDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = rawBundle.Close() }()

	_, err = ResolveAndStageURITemplates(context.Background(), appDir, rawBundle, rawIdx, URITemplateResolveOptions{
		Client: gh.newClient(t),
	})
	if err == nil || !strings.Contains(err.Error(), "exceeds maximum template file size") {
		t.Fatalf("expected max template file size error, got %v", err)
	}

	// Verify private-repo 404 maps cleanly without leaking the token.
	const secretToken = "ghp_super_secret_token_do_not_echo"
	ghPriv := &fakeGHServer{
		requireToken: "expected-other-token",
		refs:         map[string]string{"heads/main": sha},
		filesBySHA:   map[string]map[string][]byte{sha: {"roles/priv/scion-agent.yaml": []byte("default_harness_config: claude\n")}},
	}
	appDirPriv := writeTestAppDir(t, `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: priv-app
  version: 1.0.0
application:
  mountName: priv-app
templates:
  - slug: priv
    uri: gh://acme/private/roles/priv@main
`, nil)
	bPriv, idxPriv, err := projectbundle.ReadSourceDir(appDirPriv, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = bPriv.Close() }()

	_, err = ResolveAndStageURITemplates(context.Background(), appDirPriv, bPriv, idxPriv, URITemplateResolveOptions{
		Client: ghPriv.newClient(t),
		CredentialFor: func(ctx context.Context, owner, repo string) githubfetch.Credential {
			return githubfetch.Credential{Token: secretToken, Scope: "secret:test", Kind: githubfetch.CredSecret}
		},
		MapFetchError: func(slug, normalizedURI string, fetchErr error) error {
			return fmt.Errorf("template %q (%s): mapped fetch error", slug, normalizedURI)
		},
	})
	if err == nil {
		t.Fatalf("expected error for private repo auth failure")
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Fatalf("error message leaked secret token: %v", err)
	}
	if !strings.Contains(err.Error(), `template "priv" (gh://acme/private/roles/priv@main)`) {
		t.Fatalf("error message missing slug/normalized URI context: %v", err)
	}
}

func TestResolveAndStageURITemplates_DuplicateURIFanOutRejectedBeforeStaging(t *testing.T) {
	const sha = "4444444444444444444444444444444444444444"
	payload := bytes.Repeat([]byte("a"), 1024) // 1 KiB per template
	gh := &fakeGHServer{
		filesBySHA: map[string]map[string][]byte{
			sha: {
				"roles/shared/scion-agent.yaml": []byte("default_harness_config: claude\n"),
				"roles/shared/data.txt":         payload,
			},
		},
	}

	var sb strings.Builder
	sb.WriteString(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: fanout-dup
  version: 1.0.0
application:
  mountName: fanout-dup
templates:
`)
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&sb, "  - slug: dup-%02d\n    uri: gh://acme/shared/roles/shared@%s\n", i, sha)
	}

	appDir := writeTestAppDir(t, sb.String(), nil)
	rawBundle, rawIdx, err := projectbundle.ReadSourceDir(appDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = rawBundle.Close() }()

	t.Run("ByteBudgetExceeded", func(t *testing.T) {
		lim := projectbundle.DefaultSourceLimits()
		lim.MaxUnpackedBytes = 5 * 1024 // single fetch is ~1 KiB, but 10 staged copies are >10 KiB
		_, err := ResolveAndStageURITemplates(context.Background(), appDir, rawBundle, rawIdx, URITemplateResolveOptions{
			Client:       gh.newClient(t),
			SourceLimits: lim,
		})
		if err == nil || !errors.Is(err, config.ErrRemoteFetchLimit) {
			t.Fatalf("expected ErrRemoteFetchLimit for duplicate-URI byte amplification, got %v", err)
		}
		if !strings.Contains(err.Error(), "staged external templates exceed maximum control-plane size") {
			t.Fatalf("expected pre-Stage-3 byte limit error, got %v", err)
		}
	})

	t.Run("FileCountBudgetExceeded", func(t *testing.T) {
		lim := projectbundle.DefaultSourceLimits()
		lim.Limits.MaxFiles = 10 // single fetch is 2 files, but 10 staged copies are 20 files
		_, err := ResolveAndStageURITemplates(context.Background(), appDir, rawBundle, rawIdx, URITemplateResolveOptions{
			Client:       gh.newClient(t),
			SourceLimits: lim,
		})
		if err == nil || !errors.Is(err, config.ErrRemoteFetchLimit) {
			t.Fatalf("expected ErrRemoteFetchLimit for duplicate-URI file count amplification, got %v", err)
		}
		if !strings.Contains(err.Error(), "staged external templates exceed maximum control-plane file count") {
			t.Fatalf("expected pre-Stage-3 file count limit error, got %v", err)
		}
	})
}

func TestResolveAndStageURITemplates_CumulativeStage2BudgetFailsFast(t *testing.T) {
	const sha = "5555555555555555555555555555555555555555"
	chunk := bytes.Repeat([]byte("b"), 2048) // 2 KiB per distinct template
	files := make(map[string][]byte)
	var sb strings.Builder
	sb.WriteString(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: cumulative-cap
  version: 1.0.0
application:
  mountName: cumulative-cap
templates:
`)
	for i := 0; i < 6; i++ {
		slug := fmt.Sprintf("ext-%02d", i)
		fmt.Fprintf(&sb, "  - slug: %s\n    uri: gh://acme/shared/roles/%s@%s\n", slug, slug, sha)
		files["roles/"+slug+"/scion-agent.yaml"] = []byte("default_harness_config: claude\n")
		files["roles/"+slug+"/payload.txt"] = chunk
	}

	gh := &fakeGHServer{
		filesBySHA: map[string]map[string][]byte{sha: files},
	}

	appDir := writeTestAppDir(t, sb.String(), nil)
	rawBundle, rawIdx, err := projectbundle.ReadSourceDir(appDir, projectbundle.DefaultSourceLimits())
	if err != nil {
		t.Fatalf("ReadSourceDir: %v", err)
	}
	defer func() { _ = rawBundle.Close() }()

	t.Run("CumulativeBytesExceeded", func(t *testing.T) {
		lim := projectbundle.DefaultSourceLimits()
		lim.MaxUnpackedBytes = 5 * 1024 // 6 distinct templates * ~2 KiB = ~12 KiB > 5 KiB
		_, err := ResolveAndStageURITemplates(context.Background(), appDir, rawBundle, rawIdx, URITemplateResolveOptions{
			Client:       gh.newClient(t),
			SourceLimits: lim,
			Concurrency:  1,
		})
		if err == nil || !errors.Is(err, config.ErrRemoteFetchLimit) {
			t.Fatalf("expected ErrRemoteFetchLimit for cumulative Stage 2 bytes, got %v", err)
		}
		if !strings.Contains(err.Error(), "external templates exceed maximum control-plane size") {
			t.Fatalf("expected Stage 2 byte budget error, got %v", err)
		}
	})

	t.Run("CumulativeFilesExceeded", func(t *testing.T) {
		lim := projectbundle.DefaultSourceLimits()
		lim.Limits.MaxFiles = 5 // 6 distinct templates * 2 files = 12 files > 5
		_, err := ResolveAndStageURITemplates(context.Background(), appDir, rawBundle, rawIdx, URITemplateResolveOptions{
			Client:       gh.newClient(t),
			SourceLimits: lim,
			Concurrency:  1,
		})
		if err == nil || !errors.Is(err, config.ErrRemoteFetchLimit) {
			t.Fatalf("expected ErrRemoteFetchLimit for cumulative Stage 2 file count, got %v", err)
		}
		if !strings.Contains(err.Error(), "external templates exceed maximum control-plane file count") {
			t.Fatalf("expected Stage 2 file count budget error, got %v", err)
		}
	})
}
