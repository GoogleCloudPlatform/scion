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

package bitbucketfetch_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/bitbucketfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/bitbucketfetch/bitbucketfake"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

const (
	testSHA1 = "1111111111111111111111111111111111111111"
	testSHA2 = "2222222222222222222222222222222222222222"
	testSHA3 = "3333333333333333333333333333333333333333"
)

func newTestClient(fake *bitbucketfake.Server, extraAllowed ...string) *bitbucketfetch.Client {
	ep := bitbucketfetch.DefaultEndpoint()
	ep.ExtraAllowedHosts = extraAllowed
	return bitbucketfetch.New(bitbucketfetch.Options{
		Endpoint: ep,
		Doer:     fake.Doer(extraAllowed...),
		Cooldown: scmfetch.NewCooldown(nil),
	})
}

func TestEndpoint_AllowedHosts(t *testing.T) {
	ep := bitbucketfetch.DefaultEndpoint()
	got := ep.AllowedHosts()
	want := []string{"api.bitbucket.org", "bitbucket.org"}
	if !slices.Equal(got, want) {
		t.Fatalf("AllowedHosts() = %v, want %v", got, want)
	}

	// Wildcards in ExtraAllowedHosts are ignored.
	ep.ExtraAllowedHosts = []string{"*.evil.example", "cdn.bitbucket.example"}
	got = ep.AllowedHosts()
	want = []string{"api.bitbucket.org", "bitbucket.org", "cdn.bitbucket.example"}
	if !slices.Equal(got, want) {
		t.Fatalf("AllowedHosts() with extra = %v, want %v", got, want)
	}
}

func TestResolveRef(t *testing.T) {
	fake := bitbucketfake.New()
	defer fake.Close()

	repo := bitbucketfake.NewRepo("myws", "myrepo")
	repo.DefaultBranch = "main"
	repo.AddCommit(testSHA1, map[string][]byte{"README.md": []byte("hello")})
	repo.AddCommit(testSHA2, map[string][]byte{"templates/foo/scion-agent.yaml": []byte("name: foo\n")})
	repo.AddCommit(testSHA3, map[string][]byte{"templates/bar/scion-agent.yaml": []byte("name: bar\n")})
	repo.Branches["main"] = testSHA1
	repo.Branches["release/v1"] = testSHA2
	repo.Branches["release"] = testSHA1
	repo.Tags["v1.0.0"] = testSHA3
	repo.Tags["release/v1"] = testSHA3 // branch must win on tie
	fake.AddRepo(repo)

	client := newTestClient(fake)
	ctx := context.Background()

	t.Run("default branch", func(t *testing.T) {
		src, err := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo")
		if err != nil {
			t.Fatal(err)
		}
		res, resolved, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if res.CommitSHA != testSHA1 || res.Kind != scmfetch.RefDefault || resolved.Ref != "main" {
			t.Errorf("got (%+v, %+v), want sha=%s kind=default ref=main", res, resolved, testSHA1)
		}
	})

	t.Run("simple branch", func(t *testing.T) {
		src, err := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/main")
		if err != nil {
			t.Fatal(err)
		}
		res, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if res.CommitSHA != testSHA1 {
			t.Errorf("CommitSHA = %q, want %q", res.CommitSHA, testSHA1)
		}
	})

	t.Run("tag", func(t *testing.T) {
		src, err := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/v1.0.0")
		if err != nil {
			t.Fatal(err)
		}
		res, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if res.CommitSHA != testSHA3 {
			t.Errorf("CommitSHA = %q, want %q", res.CommitSHA, testSHA3)
		}
	})

	t.Run("40-hex SHA verified against server", func(t *testing.T) {
		src, err := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/" + testSHA2 + "/templates/foo")
		if err != nil {
			t.Fatal(err)
		}
		res, resolved, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if res.CommitSHA != testSHA2 || res.Kind != scmfetch.RefSHA || resolved.Path != "templates/foo" {
			t.Errorf("got (%+v, %+v)", res, resolved)
		}

		// Nonexistent 40-hex SHA must fail 404 (no unverified passthrough).
		missing := "9999999999999999999999999999999999999999"
		srcBad, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/" + missing)
		_, _, err = client.ResolveRef(ctx, srcBad, scmfetch.Credential{})
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindNotFound {
			t.Errorf("missing SHA err = %v, want KindNotFound", err)
		}

		// Server returning a different 40-hex hash than requested must fail with KindUpstream.
		fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
			if host == "api.bitbucket.org" && strings.HasSuffix(r.URL.Path, "/commit/"+testSHA2) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"hash": testSHA3})
				return true
			}
			return false
		})
		_, _, err = client.ResolveRef(ctx, src, scmfetch.Credential{})
		fake.SetOverride(nil)
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUpstream {
			t.Errorf("SHA mismatch err = %v, want KindUpstream", err)
		}
	})

	t.Run("slashed ref disambiguation longest-prefix and branch-over-tag when tag arrives first", func(t *testing.T) {
		// Return tag BEFORE branch in the JSON values array so the client's
		// branch-over-tag tie-break is exercised directly.
		fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
			if host == "api.bitbucket.org" && strings.HasSuffix(r.URL.Path, "/refs") {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"values": []map[string]any{
						{"type": "tag", "name": "release/v1", "target": map[string]any{"hash": testSHA3}},
						{"type": "branch", "name": "release/v1", "target": map[string]any{"hash": testSHA2}},
						{"type": "branch", "name": "release", "target": map[string]any{"hash": testSHA1}},
					},
				})
				return true
			}
			return false
		})
		defer fake.SetOverride(nil)

		src, err := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/release/v1/templates/foo")
		if err != nil {
			t.Fatal(err)
		}
		res, resolved, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if res.CommitSHA != testSHA2 || res.Kind != scmfetch.RefBranch {
			t.Errorf("res = %+v, want sha=%s kind=branch", res, testSHA2)
		}
		if resolved.Ref != "release/v1" || resolved.Path != "templates/foo" || len(resolved.RefAmbiguous) != 0 {
			t.Errorf("resolved = %+v, want ref=release/v1 path=templates/foo", resolved)
		}
	})

	t.Run("explicit slashed ref prefers branch over tag when tag arrives first", func(t *testing.T) {
		fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
			if host == "api.bitbucket.org" && strings.HasSuffix(r.URL.Path, "/refs") {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"values": []map[string]any{
						{"type": "tag", "name": "release/v1", "target": map[string]any{"hash": testSHA3}},
						{"type": "branch", "name": "release/v1", "target": map[string]any{"hash": testSHA2}},
					},
				})
				return true
			}
			return false
		})
		defer fake.SetOverride(nil)

		src := scmfetch.Source{
			Repo: scm.Repo{Provider: scm.Bitbucket, Host: "bitbucket.org", Path: scm.RepoPath{"myws", "myrepo"}},
			Ref:  "release/v1",
			Path: "templates/foo",
		}
		res, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if res.CommitSHA != testSHA2 || res.Kind != scmfetch.RefBranch {
			t.Errorf("res = %+v, want sha=%s kind=branch", res, testSHA2)
		}
	})

	t.Run("disambiguateRef ignores non-prefix ref names with more segments", func(t *testing.T) {
		fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
			if host == "api.bitbucket.org" && strings.HasSuffix(r.URL.Path, "/refs") {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"values": []map[string]any{
						{"type": "branch", "name": "other/v1/extra", "target": map[string]any{"hash": testSHA3}},
						{"type": "branch", "name": "release/v1", "target": map[string]any{"hash": testSHA2}},
					},
				})
				return true
			}
			return false
		})
		defer fake.SetOverride(nil)

		src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/release/v1/templates/foo")
		res, resolved, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if res.CommitSHA != testSHA2 || resolved.Ref != "release/v1" || resolved.Path != "templates/foo" {
			t.Errorf("got (%+v, %+v), want sha=%s ref=release/v1 path=templates/foo", res, resolved, testSHA2)
		}
	})

	t.Run("explicit slashed ref filters non-exact matches client-side", func(t *testing.T) {
		// Add a longer branch that contains "release/v1" as a substring; bitbucketfake
		// returns both for single-term name="release/v1", so the client must filter.
		repo.Branches["release/v1-extra"] = testSHA3
		defer delete(repo.Branches, "release/v1-extra")

		src := scmfetch.Source{
			Repo: scm.Repo{Provider: scm.Bitbucket, Host: "bitbucket.org", Path: scm.RepoPath{"myws", "myrepo"}},
			Ref:  "release/v1",
			Path: "templates/foo",
		}
		res, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if res.CommitSHA != testSHA2 || res.Kind != scmfetch.RefBranch {
			t.Errorf("res = %+v, want sha=%s kind=branch", res, testSHA2)
		}

		// Requesting a slashed ref that only matches as a substring of another branch must fail 404.
		srcMiss := scmfetch.Source{
			Repo: scm.Repo{Provider: scm.Bitbucket, Host: "bitbucket.org", Path: scm.RepoPath{"myws", "myrepo"}},
			Ref:  "release/v1-ex",
			Path: "templates/foo",
		}
		_, _, err = client.ResolveRef(ctx, srcMiss, scmfetch.Credential{})
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindNotFound {
			t.Errorf("substring-only slashed ref err = %v, want KindNotFound", err)
		}
	})

	t.Run("disambiguateRef resolves main in repo with >1000 refs containing main", func(t *testing.T) {
		ctxDL, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		bigFake := bitbucketfake.New()
		defer bigFake.Close()
		bigRepo := bitbucketfake.NewRepo("myws", "manyrefs")
		bigRepo.AddCommit(testSHA1, map[string][]byte{"tmpl/a.txt": []byte("a")})
		bigRepo.Branches["main"] = testSHA1
		for i := 0; i < 1050; i++ {
			bigRepo.Branches[fmt.Sprintf("domain-%04d", i)] = testSHA2
		}
		bigFake.AddRepo(bigRepo)

		bigClient := newTestClient(bigFake)
		src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/manyrefs/src/main/tmpl")
		res, resolved, err := bigClient.ResolveRef(ctxDL, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if res.CommitSHA != testSHA1 || resolved.Ref != "main" || resolved.Path != "tmpl" {
			t.Errorf("got (%+v, %+v)", res, resolved)
		}
		if len(bigFake.Requests()) != 1 {
			t.Errorf("expected 1 BBQL OR request, got %d", len(bigFake.Requests()))
		}
	})

	t.Run("disambiguateRef escapes BBQL quotes and operators in ref segment", func(t *testing.T) {
		fake.ResetRequests()
		src := scmfetch.Source{
			Repo:         scm.Repo{Provider: scm.Bitbucket, Host: "bitbucket.org", Path: scm.RepoPath{"myws", "myrepo"}},
			RefAmbiguous: []string{`x" OR name~"main`, `sub`},
		}
		_, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindNotFound {
			t.Fatalf("injected BBQL ref err = %v, want KindNotFound", err)
		}
		reqs := fake.Requests()
		if len(reqs) == 0 || !strings.Contains(reqs[0].RawQuery, `x%5C%22+OR+name~%5C%22main`) {
			t.Errorf("expected escaped BBQL query, got %+v", reqs)
		}
	})

	t.Run("disambiguateRef page cap fails with KindTooLarge instead of picking shorter ref", func(t *testing.T) {
		ctxDL, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		bigFake := bitbucketfake.New()
		defer bigFake.Close()
		bigRepo := bitbucketfake.NewRepo("myws", "pagedrefs")
		bigRepo.AddCommit(testSHA1, map[string][]byte{"a.txt": []byte("a")})
		bigFake.AddRepo(bigRepo)
		// Return 12 chained pages of refs on /refs so maxRefSearchPages (10) triggers.
		bigFake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
			if host == "api.bitbucket.org" && strings.HasSuffix(r.URL.Path, "/refs") {
				p := 1
				if raw := r.URL.Query().Get("page"); raw != "" {
					_, _ = fmt.Sscanf(raw, "%d", &p)
				}
				resp := map[string]any{
					"values": []map[string]any{
						{"type": "branch", "name": "feat", "target": map[string]any{"hash": testSHA1}},
					},
				}
				if p < 12 {
					resp["next"] = fmt.Sprintf("https://api.bitbucket.org/2.0/repositories/myws/pagedrefs/refs?page=%d", p+1)
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(resp)
				return true
			}
			return false
		})

		bigClient := newTestClient(bigFake)
		src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/pagedrefs/src/feat/sub/a")
		_, _, err := bigClient.ResolveRef(ctxDL, src, scmfetch.Credential{})
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindTooLarge {
			t.Fatalf("err = %v, want KindTooLarge", err)
		}
	})
}

func TestListTree(t *testing.T) {
	fake := bitbucketfake.New()
	defer fake.Close()

	repo := bitbucketfake.NewRepo("myws", "myrepo")
	c := repo.AddCommit(testSHA1, map[string][]byte{
		"tmpl/a.txt":     []byte("alpha"),
		"tmpl/sub/b.sh":  []byte("#!/bin/sh\necho hi\n"),
		"tmpl/sub/c.txt": []byte("charlie"),
		"other/x.txt":    []byte("outside"),
	})
	fe := c.Files["tmpl/sub/b.sh"]
	fe.Attributes = []string{"executable"}
	c.Files["tmpl/sub/b.sh"] = fe
	c.Files["tmpl/link.txt"] = bitbucketfake.FileEntry{Attributes: []string{"link"}, Linkname: "../other/x.txt"}
	c.Files["tmpl/submod"] = bitbucketfake.FileEntry{Attributes: []string{"subrepository"}}
	fake.AddRepo(repo)
	fake.SetTreePageSize(2) // force pagination

	client := newTestClient(fake)
	ctx := context.Background()
	src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/" + testSHA1 + "/tmpl")

	t.Run("paginated listing with sizes and executable mode", func(t *testing.T) {
		tree, err := client.ListTree(ctx, src, testSHA1, scmfetch.Credential{}, scmfetch.ImportHostedLimits())
		if err != nil {
			t.Fatalf("ListTree err = %v", err)
		}
		if len(tree.Files) != 3 {
			t.Fatalf("got %d files (%+v), want 3", len(tree.Files), tree.Files)
		}
		byPath := make(map[string]scmfetch.File)
		for _, f := range tree.Files {
			byPath[f.Path] = f
			if f.BlobSHA != "" {
				t.Errorf("file %s BlobSHA = %q, want empty", f.Path, f.BlobSHA)
			}
		}
		if byPath["a.txt"].Size != 5 || byPath["a.txt"].Mode != 0o644 {
			t.Errorf("a.txt = %+v", byPath["a.txt"])
		}
		if byPath["sub/b.sh"].Mode != 0o755 || byPath["sub/b.sh"].Size != int64(len("#!/bin/sh\necho hi\n")) {
			t.Errorf("sub/b.sh = %+v", byPath["sub/b.sh"])
		}
	})

	t.Run("symlink and submodule PolicyReject", func(t *testing.T) {
		lim := scmfetch.ImportHostedLimits()
		lim.OnSymlink = scmfetch.PolicyReject
		_, err := client.ListTree(ctx, src, testSHA1, scmfetch.Credential{}, lim)
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUnsupportedContent {
			t.Errorf("OnSymlink=PolicyReject err = %v, want KindUnsupportedContent", err)
		}

		lim2 := scmfetch.ImportHostedLimits()
		lim2.OnSubmodule = scmfetch.PolicyReject
		_, err = client.ListTree(ctx, src, testSHA1, scmfetch.Credential{}, lim2)
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUnsupportedContent {
			t.Errorf("OnSubmodule=PolicyReject err = %v, want KindUnsupportedContent", err)
		}
	})

	t.Run("listing rejects off-host next link", func(t *testing.T) {
		ctxDL, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
			if host == "api.bitbucket.org" && strings.Contains(r.URL.Path, "/src/") {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"next":   "https://evil.example/2.0/repositories/myws/myrepo/src/" + testSHA1 + "/tmpl?page=2",
					"values": []map[string]any{{"type": "commit_file", "path": "tmpl/a.txt", "size": 5}},
				})
				return true
			}
			return false
		})
		defer fake.SetOverride(nil)

		_, err := client.ListTree(ctxDL, src, testSHA1, scmfetch.Credential{}, scmfetch.ImportHostedLimits())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUnreachable {
			t.Errorf("off-host next err = %v, want KindUnreachable", err)
		}
	})

	t.Run("listing enforces MaxFileBytes and MaxTotal", func(t *testing.T) {
		lim := scmfetch.ImportHostedLimits()
		lim.MaxFileBytes = 4
		_, err := client.ListTree(ctx, src, testSHA1, scmfetch.Credential{}, lim)
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindTooLarge {
			t.Errorf("MaxFileBytes err = %v, want KindTooLarge", err)
		}

		lim2 := scmfetch.ImportHostedLimits()
		lim2.MaxTotal = 10
		_, err = client.ListTree(ctx, src, testSHA1, scmfetch.Credential{}, lim2)
		if !errors.As(err, &se) || se.Kind != scmfetch.KindTooLarge {
			t.Errorf("MaxTotal err = %v, want KindTooLarge", err)
		}
	})

	t.Run("file path passed to ListTree returns KindNotFound", func(t *testing.T) {
		fileSrc, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/" + testSHA1 + "/tmpl/a.txt")
		_, err := client.ListTree(ctx, fileSrc, testSHA1, scmfetch.Credential{}, scmfetch.ImportHostedLimits())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindNotFound {
			t.Errorf("file-as-dir err = %v, want KindNotFound", err)
		}
	})

	t.Run("HTML file path passed to ListTree returns KindNotFound not KindAuthRejected", func(t *testing.T) {
		fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
			if host == "api.bitbucket.org" && strings.HasSuffix(r.URL.Path, "/tmpl/index.html") {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("<!DOCTYPE html><html><body>Hello</body></html>"))
				return true
			}
			return false
		})
		defer fake.SetOverride(nil)

		htmlSrc, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/" + testSHA1 + "/tmpl/index.html")
		_, err := client.ListTree(ctx, htmlSrc, testSHA1, scmfetch.Credential{}, scmfetch.ImportHostedLimits())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindNotFound {
			t.Errorf("HTML file-as-dir err = %v, want KindNotFound", err)
		}
	})

	t.Run("tree pagination page cap fails fast with KindTooLarge", func(t *testing.T) {
		ctxDL, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
			if host == "api.bitbucket.org" && strings.Contains(r.URL.Path, "/src/") {
				p := 1
				if raw := r.URL.Query().Get("page"); raw != "" {
					_, _ = fmt.Sscanf(raw, "%d", &p)
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"next": fmt.Sprintf("https://api.bitbucket.org%s?max_depth=100&pagelen=100&page=%d", r.URL.Path, p+1),
					"values": []map[string]any{
						{"type": "commit_file", "path": fmt.Sprintf("tmpl/f%04d.txt", p), "size": 1},
					},
				})
				return true
			}
			return false
		})
		defer fake.SetOverride(nil)

		_, err := client.ListTree(ctxDL, src, testSHA1, scmfetch.Credential{}, scmfetch.ImportHostedLimits())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindTooLarge {
			t.Fatalf("tree page cap err = %v, want KindTooLarge", err)
		}
	})
}

func TestFetchFile(t *testing.T) {
	fake := bitbucketfake.New()
	defer fake.Close()

	repo := bitbucketfake.NewRepo("myws", "myrepo")
	repo.AddCommit(testSHA1, map[string][]byte{
		"tmpl/hello.txt": []byte("hello world"),
	})
	fake.AddRepo(repo)

	client := newTestClient(fake)
	ctx := context.Background()
	src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/" + testSHA1 + "/tmpl")

	t.Run("downloads raw file", func(t *testing.T) {
		var buf bytes.Buffer
		err := client.FetchFile(ctx, src, testSHA1, scmfetch.File{Path: "hello.txt", Size: 11}, scmfetch.Credential{}, &buf)
		if err != nil {
			t.Fatalf("FetchFile err = %v", err)
		}
		if buf.String() != "hello world" {
			t.Errorf("got %q, want %q", buf.String(), "hello world")
		}
	})

	t.Run("mid-stream cap rejects oversized response", func(t *testing.T) {
		var buf bytes.Buffer
		err := client.FetchFile(ctx, src, testSHA1, scmfetch.File{Path: "hello.txt", Size: 5}, scmfetch.Credential{}, &buf)
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindTooLarge {
			t.Fatalf("err = %v, want KindTooLarge", err)
		}
	})

	t.Run("short response fails size mismatch", func(t *testing.T) {
		var buf bytes.Buffer
		err := client.FetchFile(ctx, src, testSHA1, scmfetch.File{Path: "hello.txt", Size: 100}, scmfetch.Credential{}, &buf)
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUpstream {
			t.Fatalf("err = %v, want KindUpstream", err)
		}
	})
}

func TestFetchFolder(t *testing.T) {
	const tok = "bb-access-token-fake-123"
	ctx := context.Background()
	cred := scmfetch.Credential{Token: tok, Kind: scmfetch.CredSecret}

	newFixture := func(t *testing.T) (*bitbucketfake.Server, *bitbucketfetch.Client) {
		t.Helper()
		fake := bitbucketfake.New()
		t.Cleanup(fake.Close)

		repo := bitbucketfake.NewRepo("myws", "myrepo")
		repo.Private = true
		repo.AcceptedTokens = []string{tok}
		repo.DefaultBranch = "main"
		c := repo.AddCommit(testSHA1, map[string][]byte{
			"templates/foo/scion-agent.yaml": []byte("name: foo\n"),
			"templates/foo/run.sh":           []byte("#!/bin/sh\necho ok\n"),
			"README.md":                      []byte("root readme"),
		})
		fe := c.Files["templates/foo/run.sh"]
		fe.Attributes = []string{"executable"}
		c.Files["templates/foo/run.sh"] = fe
		repo.Branches["main"] = testSHA1
		repo.Branches["release/v2"] = testSHA1
		fake.AddRepo(repo)

		return fake, newTestClient(fake)
	}

	addPublicRepo := func(fake *bitbucketfake.Server) {
		pubRepo := bitbucketfake.NewRepo("pubws", "pubrepo")
		pubRepo.Private = false
		pubRepo.DefaultBranch = "main"
		pubRepo.AddCommit(testSHA1, map[string][]byte{
			"templates/foo/scion-agent.yaml": []byte("name: foo\n"),
			"templates/foo/run.sh":           []byte("#!/bin/sh\necho ok\n"),
			"README.md":                      []byte("root readme"),
		})
		pubRepo.Branches["main"] = testSHA1
		fake.AddRepo(pubRepo)
	}

	tarballLim := func() scmfetch.Limits {
		l := scmfetch.ImportHostedLimits()
		l.RawMaxFiles = -1
		return l
	}

	t.Run("small folder uses raw strategy on api.bitbucket.org with zero /get/ requests", func(t *testing.T) {
		fake, client := newFixture(t)
		// Fail the test if /get/ is ever requested for a small folder (even if
		// the whole-repo tarball would exceed MaxDownload).
		fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
			if host == "bitbucket.org" && strings.Contains(r.URL.Path, "/get/") {
				t.Errorf("unexpected /get/ tarball request for small folder: %s", r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
			return false
		})
		defer fake.SetOverride(nil)

		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()

		src, err := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/release/v2/templates/foo")
		if err != nil {
			t.Fatal(err)
		}
		lim := scmfetch.ImportHostedLimits()
		lim.MaxDownload = 1 // tarball would exceed MaxDownload, raw must still succeed
		res, err := client.FetchFolder(ctx, src, cred, root, lim)
		if err != nil {
			t.Fatalf("FetchFolder err = %v", err)
		}
		if res.CommitSHA != testSHA1 || res.Files != 2 || res.Strategy != scmfetch.StrategyRaw {
			t.Errorf("FolderResult = %+v, want StrategyRaw with 2 files", res)
		}
		got, err := root.ReadFile("scion-agent.yaml")
		if err != nil || string(got) != "name: foo\n" {
			t.Errorf("scion-agent.yaml = (%q, %v)", string(got), err)
		}
		if _, err := root.Stat("README.md"); !os.IsNotExist(err) {
			t.Errorf("outside-subpath README.md should not be extracted")
		}
		for _, req := range fake.Requests() {
			if req.Host != "api.bitbucket.org" {
				t.Errorf("raw strategy contacted non-API host %q path %q", req.Host, req.Path)
			}
			if req.Authorization != "Bearer "+tok {
				t.Errorf("host %s path %s Authorization = %q, want Bearer %s", req.Host, req.Path, req.Authorization, tok)
			}
		}
	})

	t.Run("raw strategy cleans dst when raw file length mismatches listing", func(t *testing.T) {
		fake, client := newFixture(t)
		mismatchRepo := bitbucketfake.NewRepo("myws", "rawmismatch")
		mc := mismatchRepo.AddCommit(testSHA2, map[string][]byte{
			"tmpl/ok.txt":  []byte("ok"),
			"tmpl/bad.txt": []byte("actual-bytes-longer"),
		})
		wrongSize := int64(5)
		fe := mc.Files["tmpl/bad.txt"]
		fe.OverrideSize = &wrongSize
		mc.Files["tmpl/bad.txt"] = fe
		mismatchRepo.Branches["main"] = testSHA2
		fake.AddRepo(mismatchRepo)

		dir := t.TempDir()
		root, _ := os.OpenRoot(dir)
		defer func() { _ = root.Close() }()
		_ = root.WriteFile("preexisting.txt", []byte("keep"), 0o644)

		src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/rawmismatch/src/main/tmpl")
		_, err := client.FetchFolder(ctx, src, scmfetch.Credential{}, root, scmfetch.ImportHostedLimits())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindTooLarge {
			t.Fatalf("err = %v, want KindTooLarge", err)
		}
		if _, err := root.Stat("ok.txt"); !os.IsNotExist(err) {
			t.Errorf("ok.txt should have been cleaned up on raw error")
		}
		if _, err := root.Stat("bad.txt"); !os.IsNotExist(err) {
			t.Errorf("bad.txt should have been cleaned up on raw error")
		}
		if _, err := root.Stat("preexisting.txt"); err != nil {
			t.Errorf("preexisting.txt must be preserved: %v", err)
		}
	})

	t.Run("large private folder with token uses raw strategy and never hits /get/", func(t *testing.T) {
		fake, client := newFixture(t)
		fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
			if host == "bitbucket.org" {
				t.Errorf("credentialed FetchFolder must never contact bitbucket.org: %s", r.URL.Path)
				w.WriteHeader(http.StatusForbidden)
				return true
			}
			return false
		})
		defer fake.SetOverride(nil)

		for _, rawMax := range []int{1, -1} {
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			src, err := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/release/v2/templates/foo")
			if err != nil {
				_ = root.Close()
				t.Fatal(err)
			}
			lim := scmfetch.ImportHostedLimits()
			lim.RawMaxFiles = rawMax // over raw threshold or raw disabled -> credentialed still uses API raw
			res, err := client.FetchFolder(ctx, src, cred, root, lim)
			if err != nil {
				_ = root.Close()
				t.Fatalf("FetchFolder(RawMaxFiles=%d) err = %v", rawMax, err)
			}
			if res.CommitSHA != testSHA1 || res.Files != 2 || res.Strategy != scmfetch.StrategyRaw {
				t.Errorf("FolderResult(RawMaxFiles=%d) = %+v, want StrategyRaw with 2 files", rawMax, res)
			}
			got, err := root.ReadFile("scion-agent.yaml")
			if err != nil || string(got) != "name: foo\n" {
				t.Errorf("scion-agent.yaml = (%q, %v)", string(got), err)
			}
			if _, err := root.Stat("README.md"); !os.IsNotExist(err) {
				t.Errorf("outside-subpath README.md should not be extracted")
			}
			_ = root.Close()
		}

		for _, req := range fake.Requests() {
			if req.Host != "api.bitbucket.org" {
				t.Errorf("credentialed request hit non-API host %q path %q", req.Host, req.Path)
			}
			if req.Authorization != "Bearer "+tok {
				t.Errorf("host %s path %s Authorization = %q, want Bearer %s", req.Host, req.Path, req.Authorization, tok)
			}
		}
	})

	t.Run("over-limit private folder with token fails with KindTooLarge without hitting /get/", func(t *testing.T) {
		fake, client := newFixture(t)
		dir := t.TempDir()
		root, _ := os.OpenRoot(dir)
		defer func() { _ = root.Close() }()

		src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/main/templates/foo")
		lim := scmfetch.ImportHostedLimits()
		lim.MaxFiles = 1 // 2 files in templates/foo exceeds MaxFiles
		_, err := client.FetchFolder(ctx, src, cred, root, lim)
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindTooLarge {
			t.Fatalf("over-limit private err = %v, want KindTooLarge", err)
		}
		for _, req := range fake.Requests() {
			if req.Host == "bitbucket.org" {
				t.Errorf("unexpected bitbucket.org request %s", req.Path)
			}
		}
	})

	t.Run("large public folder anonymously uses tarball strategy", func(t *testing.T) {
		fake, client := newFixture(t)
		addPublicRepo(fake)

		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()

		src, err := bitbucketfetch.ParseWebURL("https://bitbucket.org/pubws/pubrepo/src/main/templates/foo")
		if err != nil {
			t.Fatal(err)
		}
		lim := scmfetch.ImportHostedLimits()
		lim.RawMaxFiles = 1 // 2 files > 1 -> anonymous fetch uses tarball
		res, err := client.FetchFolder(ctx, src, scmfetch.Credential{}, root, lim)
		if err != nil {
			t.Fatalf("FetchFolder err = %v", err)
		}
		if res.CommitSHA != testSHA1 || res.Files != 2 || res.Strategy != scmfetch.StrategyTarball {
			t.Errorf("FolderResult = %+v, want StrategyTarball", res)
		}
		got, err := root.ReadFile("scion-agent.yaml")
		if err != nil || string(got) != "name: foo\n" {
			t.Errorf("scion-agent.yaml = (%q, %v)", string(got), err)
		}
		if _, err := root.Stat("README.md"); !os.IsNotExist(err) {
			t.Errorf("outside-subpath README.md should not be extracted")
		}

		var sawTarball bool
		for _, req := range fake.Requests() {
			if req.Authorization != "" {
				t.Errorf("anonymous request to %s carried Authorization %q", req.Host, req.Authorization)
			}
			if req.Host == "bitbucket.org" && strings.Contains(req.Path, "/get/") {
				sawTarball = true
			}
		}
		if !sawTarball {
			t.Errorf("expected /get/ tarball request for large anonymous folder")
		}
	})

	t.Run("bitbucketfake rejects any Authorization on /get/ with 403", func(t *testing.T) {
		fake, _ := newFixture(t)
		resp, err := fake.Doer().Open(ctx, scmfetch.Request{
			URL:           "https://bitbucket.org/myws/myrepo/get/" + testSHA1 + ".tar.gz",
			Authorization: "Bearer " + tok,
		})
		if err != nil {
			t.Fatalf("Doer.Open err = %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		if resp.Status != http.StatusForbidden || !strings.Contains(buf.String(), "This API is not accessible by this authentication mechanism") {
			t.Errorf("got status=%d body=%q, want 403 with auth-mechanism message", resp.Status, buf.String())
		}
	})

	t.Run("tarball top-dir missing SHA prefix fails with KindUpstream and cleans dst", func(t *testing.T) {
		fake, client := newFixture(t)
		badRepo := bitbucketfake.NewRepo("myws", "badtop")
		bc := badRepo.AddCommit(testSHA2, map[string][]byte{"a.txt": []byte("data")})
		bc.OverrideTopDir = "myws-badtop-deadbeef0000"
		badRepo.Branches["main"] = testSHA2
		fake.AddRepo(badRepo)

		dir := t.TempDir()
		root, _ := os.OpenRoot(dir)
		defer func() { _ = root.Close() }()
		_ = root.WriteFile("preexisting.txt", []byte("keep"), 0o644)

		src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/badtop/src/main")
		_, err := client.FetchFolder(ctx, src, scmfetch.Credential{}, root, tarballLim())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUpstream {
			t.Fatalf("err = %v, want KindUpstream", err)
		}
		if _, err := root.Stat("a.txt"); !os.IsNotExist(err) {
			t.Errorf("a.txt should have been cleaned up on error")
		}
		if _, err := root.Stat("preexisting.txt"); err != nil {
			t.Errorf("preexisting.txt must be preserved: %v", err)
		}
	})

	t.Run("tarball PAX commit SHA mismatch fails with KindUpstream and cleans written files", func(t *testing.T) {
		fake, client := newFixture(t)
		paxRepo := bitbucketfake.NewRepo("myws", "badpax")
		pc := paxRepo.AddCommit(testSHA2, map[string][]byte{"a.txt": []byte("data")})
		wrongPAX := testSHA3
		pc.OverridePAXSHA = &wrongPAX
		paxRepo.Branches["main"] = testSHA2
		fake.AddRepo(paxRepo)

		dir := t.TempDir()
		root, _ := os.OpenRoot(dir)
		defer func() { _ = root.Close() }()
		_ = root.WriteFile("preexisting.txt", []byte("keep"), 0o644)

		src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/badpax/src/main")
		_, err := client.FetchFolder(ctx, src, scmfetch.Credential{}, root, tarballLim())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUpstream {
			t.Fatalf("err = %v, want KindUpstream", err)
		}
		if _, err := root.Stat("a.txt"); !os.IsNotExist(err) {
			t.Errorf("a.txt should have been cleaned up after PAX mismatch")
		}
		if _, err := root.Stat("preexisting.txt"); err != nil {
			t.Errorf("preexisting.txt must be preserved: %v", err)
		}
	})

	t.Run("tarball file size mismatch against listing fails with KindUpstream and cleans written files", func(t *testing.T) {
		fake, client := newFixture(t)
		szRepo := bitbucketfake.NewRepo("myws", "badsz")
		sc := szRepo.AddCommit(testSHA2, map[string][]byte{"a.txt": []byte("hello")})
		fe := sc.Files["a.txt"]
		fe.ArchiveContent = []byte("hello tampered")
		sc.Files["a.txt"] = fe
		szRepo.Branches["main"] = testSHA2
		fake.AddRepo(szRepo)

		dir := t.TempDir()
		root, _ := os.OpenRoot(dir)
		defer func() { _ = root.Close() }()
		_ = root.WriteFile("preexisting.txt", []byte("keep"), 0o644)

		src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/badsz/src/main")
		_, err := client.FetchFolder(ctx, src, scmfetch.Credential{}, root, tarballLim())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUpstream {
			t.Fatalf("err = %v, want KindUpstream", err)
		}
		if _, err := root.Stat("a.txt"); !os.IsNotExist(err) {
			t.Errorf("a.txt should have been cleaned up after size mismatch")
		}
		if _, err := root.Stat("preexisting.txt"); err != nil {
			t.Errorf("preexisting.txt must be preserved: %v", err)
		}
	})

	t.Run("device entry inside subpath fails with KindUnsupportedContent", func(t *testing.T) {
		fake, client := newFixture(t)
		devRepo := bitbucketfake.NewRepo("myws", "devrepo")
		dc := devRepo.AddCommit(testSHA2, map[string][]byte{"sub/a.txt": []byte("ok")})
		dc.ExtraArchiveEntries = []bitbucketfake.ArchiveEntry{
			{Name: "myws-devrepo-" + testSHA2[:12] + "/sub/devnull", Typeflag: tar.TypeChar},
		}
		devRepo.Branches["main"] = testSHA2
		fake.AddRepo(devRepo)

		dir := t.TempDir()
		root, _ := os.OpenRoot(dir)
		defer func() { _ = root.Close() }()

		src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/devrepo/src/main/sub")
		_, err := client.FetchFolder(ctx, src, scmfetch.Credential{}, root, tarballLim())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUnsupportedContent {
			t.Fatalf("err = %v, want KindUnsupportedContent", err)
		}
	})

	t.Run("HTML sign-in page on archive with octet-stream Content-Type caught by body peek", func(t *testing.T) {
		fake, client := newFixture(t)
		addPublicRepo(fake)
		fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
			if host == "bitbucket.org" && strings.Contains(r.URL.Path, "/get/") {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("<!DOCTYPE html><html><body>Log in to Atlassian</body></html>"))
				return true
			}
			return false
		})
		defer fake.SetOverride(nil)

		dir := t.TempDir()
		root, _ := os.OpenRoot(dir)
		defer func() { _ = root.Close() }()

		src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/pubws/pubrepo/src/main/templates/foo")
		_, err := client.FetchFolder(ctx, src, scmfetch.Credential{}, root, tarballLim())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindAuthRejected {
			t.Fatalf("err = %v, want KindAuthRejected", err)
		}
	})
}

func TestRedirectsNeverCarryAuthorization(t *testing.T) {
	fake := bitbucketfake.New()
	defer fake.Close()

	const tok = "bb-secret-never-forward"
	repo := bitbucketfake.NewRepo("myws", "redir")
	repo.Private = true
	repo.AcceptedTokens = []string{tok}
	repo.AddCommit(testSHA1, map[string][]byte{"a.txt": []byte("ok")})
	repo.Branches["main"] = testSHA1
	fake.AddRepo(repo)

	fake.AddHost("cdn.bitbucket.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"hash":"` + testSHA1 + `"}`))
	}))

	fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
		if host == "api.bitbucket.org" && strings.HasSuffix(r.URL.Path, "/commit/main") {
			http.Redirect(w, r, "https://cdn.bitbucket.example/commit/main", http.StatusFound)
			return true
		}
		return false
	})

	t.Run("allowlisted redirect strips Authorization", func(t *testing.T) {
		fake.ResetRequests()
		client := newTestClient(fake, "cdn.bitbucket.example")
		src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/redir/src/main")
		res, _, err := client.ResolveRef(context.Background(), src, scmfetch.Credential{Token: tok, Kind: scmfetch.CredSecret})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if res.CommitSHA != testSHA1 {
			t.Fatalf("sha = %q, want %q", res.CommitSHA, testSHA1)
		}
		var sawCDN bool
		for _, req := range fake.Requests() {
			if req.Host == "cdn.bitbucket.example" {
				sawCDN = true
				if req.Authorization != "" {
					t.Errorf("redirect hop carried Authorization: %q", req.Authorization)
				}
			}
		}
		if !sawCDN {
			t.Errorf("expected redirect request to cdn.bitbucket.example")
		}
	})

	t.Run("non-allowlisted redirect fails with KindUnreachable and never leaks token", func(t *testing.T) {
		client := newTestClient(fake) // cdn.bitbucket.example NOT allowlisted
		src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/redir/src/main")
		_, _, err := client.ResolveRef(context.Background(), src, scmfetch.Credential{Token: tok, Kind: scmfetch.CredSecret})
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUnreachable {
			t.Fatalf("err = %v, want KindUnreachable", err)
		}
		if strings.Contains(err.Error(), tok) || strings.Contains(err.Error(), "cdn.bitbucket.example") {
			t.Errorf("error leaked secret or redirect host: %q", err.Error())
		}
	})
}

func TestClassifyStatusAndCooldownIsolation(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	cred := scmfetch.Credential{Token: "secret-bb-token", Kind: scmfetch.CredSecret}

	cases := []struct {
		name   string
		status int
		header http.Header
		body   []byte
		want   scmfetch.Kind
	}{
		{"401", 401, nil, nil, scmfetch.KindAuthRejected},
		{"403", 403, nil, nil, scmfetch.KindForbidden},
		{"403 rate limited", 403, http.Header{"X-Ratelimit-Remaining": {"0"}}, nil, scmfetch.KindRateLimited},
		{"404", 404, nil, nil, scmfetch.KindNotFound},
		{"429", 429, http.Header{"Retry-After": {"45"}}, nil, scmfetch.KindRateLimited},
		{"203", 203, nil, nil, scmfetch.KindAuthRejected},
		{"200 HTML header", 200, http.Header{"Content-Type": {"text/html"}}, nil, scmfetch.KindAuthRejected},
		{"200 HTML body", 200, nil, []byte("<!DOCTYPE html><html></html>"), scmfetch.KindAuthRejected},
		{"502", 502, nil, nil, scmfetch.KindUpstream},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			se := bitbucketfetch.ClassifyStatus(tc.status, tc.header, tc.body, "myws/myrepo", cred, now)
			if se.Kind != tc.want || se.Provider != scm.Bitbucket {
				t.Errorf("ClassifyStatus = (%s, %s), want (%s, bitbucket)", se.Kind, se.Provider, tc.want)
			}
			if strings.Contains(se.Error(), cred.Token) {
				t.Errorf("error leaked token: %q", se.Error())
			}
		})
	}

	t.Run("default cooldown is isolated from scmfetch.SharedCooldown", func(t *testing.T) {
		fake := bitbucketfake.New()
		defer fake.Close()
		fake.SetOverride(func(host string, w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		})

		bbClient := bitbucketfetch.New(bitbucketfetch.Options{Doer: fake.Doer()})
		scope := "bitbucket:test-isolation-" + t.Name()
		src, _ := bitbucketfetch.ParseWebURL("https://bitbucket.org/myws/myrepo/src/main")
		_, _, err := bbClient.ResolveRef(context.Background(), src, scmfetch.Credential{Scope: scope})
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindRateLimited {
			t.Fatalf("err = %v, want KindRateLimited", err)
		}
		if _, active := scmfetch.SharedCooldown().Active(scope); active {
			t.Errorf("bitbucketfetch default cooldown must not pollute scmfetch.SharedCooldown()")
		}
	})
}

func TestRegistryRegistration(t *testing.T) {
	fake := bitbucketfake.New()
	defer fake.Close()

	reg := scmfetch.NewRegistry(nil)
	bitbucketfetch.Register(reg, newTestClient(fake))

	f, src, err := reg.ForURL("https://bitbucket.org/myws/myrepo/src/main/templates/foo")
	if err != nil {
		t.Fatalf("ForURL err = %v", err)
	}
	if f.Provider() != scm.Bitbucket || src.Repo.Canonical() != "bitbucket.org/myws/myrepo" {
		t.Errorf("got provider=%s repo=%s", f.Provider(), src.Repo.Canonical())
	}
}
