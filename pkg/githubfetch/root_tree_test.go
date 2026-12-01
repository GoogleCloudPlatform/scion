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

package githubfetch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestListRootTree_SliceSubpaths(t *testing.T) {
	const (
		commitSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		rootSHA   = "1111111111111111111111111111111111111111"
		alphaSHA  = "2222222222222222222222222222222222222222"
		betaSHA   = "3333333333333333333333333333333333333333"
		docsSHA   = "4444444444444444444444444444444444444444"
		assetsSHA = "5555555555555555555555555555555555555555"
	)

	var gotURLs []string
	doer := funcDoer(func(_ context.Context, r Request) (*Response, error) {
		gotURLs = append(gotURLs, r.URL)
		payload := map[string]any{
			"sha":       rootSHA,
			"truncated": false,
			"tree": []map[string]any{
				{"path": "templates", "mode": "040000", "type": "tree", "sha": "9999999999999999999999999999999999999999"},
				{"path": "templates/alpha", "mode": "040000", "type": "tree", "sha": alphaSHA},
				{"path": "templates/alpha/scion-agent.yaml", "mode": "100644", "type": "blob", "sha": "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", "size": 42},
				{"path": "templates/alpha/bin/run.sh", "mode": "100755", "type": "blob", "sha": "a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2", "size": 17},
				{"path": "templates/beta", "mode": "040000", "type": "tree", "sha": betaSHA},
				{"path": "templates/beta/scion-agent.yaml", "mode": "100644", "type": "blob", "sha": "b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1", "size": 30},
				// Unrelated folders with a symlink and an oversized blob:
				// ListRootTree must not reject the whole repo for these.
				{"path": "docs", "mode": "040000", "type": "tree", "sha": docsSHA},
				{"path": "docs/link", "mode": "120000", "type": "blob", "sha": "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1", "size": 5},
				{"path": "assets", "mode": "040000", "type": "tree", "sha": assetsSHA},
				{"path": "assets/big.bin", "mode": "100644", "type": "blob", "sha": "d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1", "size": 5000},
			},
		}
		b, _ := json.Marshal(payload)
		return &Response{
			Status: http.StatusOK,
			Header: http.Header{"Content-Type": {"application/json"}},
			Body:   io.NopCloser(strings.NewReader(string(b))),
		}, nil
	})

	client := New(Options{Endpoint: DefaultEndpoint(), Doer: doer})
	src := Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/alpha"}
	rt, err := client.ListRootTree(context.Background(), src, commitSHA, Credential{})
	if err != nil {
		t.Fatalf("ListRootTree failed: %v", err)
	}
	if rt.Truncated {
		t.Fatalf("expected Truncated=false")
	}
	if rt.TreeSHA != rootSHA {
		t.Fatalf("got root TreeSHA %q, want %q", rt.TreeSHA, rootSHA)
	}
	if len(gotURLs) != 1 || gotURLs[0] != "https://api.github.com/repos/acme/repo/git/trees/"+commitSHA+"?recursive=1" {
		t.Fatalf("unexpected URLs: %v", gotURLs)
	}
	if rt.EstimatedBytes() <= 0 {
		t.Fatalf("expected positive EstimatedBytes, got %d", rt.EstimatedBytes())
	}

	lim := Limits{
		MaxFiles:     10,
		MaxFileBytes: 1000,
		MaxTotal:     2000,
		OnSymlink:    PolicyReject,
		OnSubmodule:  PolicyReject,
	}

	alpha, found, err := rt.Slice("templates/alpha", lim)
	if err != nil || !found {
		t.Fatalf("Slice(templates/alpha): found=%v err=%v", found, err)
	}
	if alpha.TreeSHA != alphaSHA {
		t.Fatalf("alpha.TreeSHA = %q, want %q", alpha.TreeSHA, alphaSHA)
	}
	if len(alpha.Files) != 2 {
		t.Fatalf("alpha.Files len = %d, want 2: %+v", len(alpha.Files), alpha.Files)
	}
	if alpha.Files[0].Path != "scion-agent.yaml" || alpha.Files[0].Mode != 0o644 {
		t.Fatalf("unexpected alpha.Files[0]: %+v", alpha.Files[0])
	}
	if alpha.Files[1].Path != "bin/run.sh" || alpha.Files[1].Mode != 0o755 {
		t.Fatalf("unexpected alpha.Files[1]: %+v", alpha.Files[1])
	}

	beta, found, err := rt.Slice("/templates/beta/", lim)
	if err != nil || !found {
		t.Fatalf("Slice(templates/beta): found=%v err=%v", found, err)
	}
	if beta.TreeSHA != betaSHA || len(beta.Files) != 1 || beta.Files[0].Path != "scion-agent.yaml" {
		t.Fatalf("unexpected beta tree: %+v", beta)
	}

	// Subfolder with symlink must still be rejected by limits.
	_, found, err = rt.Slice("docs", lim)
	if !found || err == nil {
		t.Fatalf("expected symlink rejection for docs, got found=%v err=%v", found, err)
	}
	var ghe *Error
	if !errors.As(err, &ghe) || ghe.Kind != KindUnsupportedContent {
		t.Fatalf("expected KindUnsupportedContent, got %v", err)
	}

	// Subfolder with oversized file must still be rejected by limits.
	_, found, err = rt.Slice("assets", lim)
	if !found || err == nil {
		t.Fatalf("expected size rejection for assets, got found=%v err=%v", found, err)
	}
	if !errors.As(err, &ghe) || ghe.Kind != KindTooLarge {
		t.Fatalf("expected KindTooLarge, got %v", err)
	}

	// Missing subfolder returns found=false, err=nil so caller can fall back.
	_, found, err = rt.Slice("templates/missing", lim)
	if found || err != nil {
		t.Fatalf("Slice(templates/missing): expected found=false err=nil, got found=%v err=%v", found, err)
	}

	// Subpath pointing to a blob or symlink (not a tree) must return found=false, err=nil.
	for _, nonTree := range []string{"templates/alpha/scion-agent.yaml", "docs/link"} {
		_, found, err = rt.Slice(nonTree, lim)
		if found || err != nil {
			t.Fatalf("Slice(%q): expected found=false err=nil for non-tree entry, got found=%v err=%v", nonTree, found, err)
		}
	}

	// Repo root slice with permissive limits returns root TreeSHA.
	rootLim := Limits{MaxFiles: 100, MaxFileBytes: 10000, MaxTotal: 20000, OnSymlink: PolicySkip, OnSubmodule: PolicySkip}
	rootSlice, found, err := rt.Slice("", rootLim)
	if err != nil || !found {
		t.Fatalf("Slice(root): found=%v err=%v", found, err)
	}
	if rootSlice.TreeSHA != rootSHA {
		t.Fatalf("rootSlice.TreeSHA = %q, want %q", rootSlice.TreeSHA, rootSHA)
	}
}

func TestListRootTree_Truncated(t *testing.T) {
	const commitSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	doer := funcDoer(func(_ context.Context, _ Request) (*Response, error) {
		return &Response{
			Status: http.StatusOK,
			Header: http.Header{"Content-Type": {"application/json"}},
			Body:   io.NopCloser(strings.NewReader(`{"sha":"1111111111111111111111111111111111111111","truncated":true,"tree":[]}`)),
		}, nil
	})
	client := New(Options{Endpoint: DefaultEndpoint(), Doer: doer})
	rt, err := client.ListRootTree(context.Background(), Source{Owner: "acme", Repo: "mono"}, commitSHA, Credential{})
	if err != nil {
		t.Fatalf("ListRootTree on truncated response must not error, got: %v", err)
	}
	if !rt.Truncated {
		t.Fatalf("expected Truncated=true")
	}
	tree, found, err := rt.Slice("templates/alpha", ImportHostedLimits())
	if found || err != nil || !tree.Truncated {
		t.Fatalf("Slice on truncated RootTree: got found=%v err=%v truncated=%v", found, err, tree.Truncated)
	}
}

func TestDisambiguateRef_RepoAccessibleOnSynthesized404(t *testing.T) {
	src := Source{
		Owner:        "acme",
		Repo:         "private-repo",
		RefAmbiguous: []string{"deleted-branch", "templates", "foo"},
	}
	cred := Credential{Kind: CredSecret, Token: "ghp_test"}

	t.Run("200 empty matching-refs marks RepoAccessible=true", func(t *testing.T) {
		doer := funcDoer(func(_ context.Context, _ Request) (*Response, error) {
			return &Response{
				Status: http.StatusOK,
				Header: http.Header{"Content-Type": {"application/json"}},
				Body:   io.NopCloser(strings.NewReader(`[]`)),
			}, nil
		})
		client := New(Options{Endpoint: DefaultEndpoint(), Doer: doer})
		_, _, _, err := client.ResolveRefConditional(context.Background(), src, cred, "")
		var ghe *Error
		if !errors.As(err, &ghe) {
			t.Fatalf("expected *Error, got %v", err)
		}
		if ghe.Kind != KindNotFound {
			t.Fatalf("expected KindNotFound, got %v", ghe.Kind)
		}
		if !ghe.RepoAccessible {
			t.Fatalf("expected RepoAccessible=true when matching-refs returned 200 []")
		}
	})

	t.Run("404 matching-refs leaves RepoAccessible=false", func(t *testing.T) {
		doer := funcDoer(func(_ context.Context, _ Request) (*Response, error) {
			return &Response{
				Status: http.StatusNotFound,
				Header: http.Header{},
				Body:   io.NopCloser(strings.NewReader(`{"message":"Not Found"}`)),
			}, nil
		})
		client := New(Options{Endpoint: DefaultEndpoint(), Doer: doer})
		_, _, _, err := client.ResolveRefConditional(context.Background(), src, cred, "")
		var ghe *Error
		if !errors.As(err, &ghe) {
			t.Fatalf("expected *Error, got %v", err)
		}
		if ghe.Kind != KindNotFound {
			t.Fatalf("expected KindNotFound, got %v", ghe.Kind)
		}
		if ghe.RepoAccessible {
			t.Fatalf("expected RepoAccessible=false when matching-refs returned 404")
		}
	})
}
