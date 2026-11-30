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

package adofetch_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/adofetch"
	"github.com/GoogleCloudPlatform/scion/pkg/adofetch/adofake"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

const (
	testSHA1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testSHA2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testSHA3 = "cccccccccccccccccccccccccccccccccccccccc"
	testTagO = "dddddddddddddddddddddddddddddddddddddddd"
	testTree = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

func newTestClient(fake *adofake.Server, extraAllowed ...string) *adofetch.Client {
	return adofetch.New(adofetch.Options{
		Endpoint: adofetch.Endpoint{
			APIBase:           "https://dev.azure.com",
			WebHost:           "dev.azure.com",
			ExtraAllowedHosts: extraAllowed,
		},
		Doer:     fake.Doer(extraAllowed...),
		Cooldown: scmfetch.NewCooldown(nil),
	})
}

func testLimits() scmfetch.Limits {
	return scmfetch.Limits{
		MaxFiles:     100,
		MaxNameBytes: 4096,
		MaxFileBytes: 1 << 20,
		MaxTotal:     4 << 20,
		MaxDownload:  4 << 20,
		MaxUnpacked:  8 << 20,
		OnSymlink:    scmfetch.PolicySkip,
		OnSubmodule:  scmfetch.PolicySkip,
	}
}

func TestDefaultEndpointAllowedHosts(t *testing.T) {
	ep := adofetch.DefaultEndpoint()
	got := ep.AllowedHosts()
	if len(got) != 1 || got[0] != "dev.azure.com" {
		t.Fatalf("DefaultEndpoint().AllowedHosts() = %v, want [dev.azure.com]", got)
	}
}

func TestResolveRef_DefaultBranchTagAnnotatedAndSHA(t *testing.T) {
	fake := adofake.New()
	defer fake.Close()

	repo := adofake.NewRepo("acme", "proj", "repo")
	repo.DefaultBranch = "main"
	repo.Branches["main"] = testSHA1
	repo.Branches["release/2026/q4"] = testSHA2
	repo.Tags["v1.0.0"] = testSHA2
	repo.AnnotatedTags["v2.0.0"] = [2]string{testTagO, testSHA3}
	repo.AddCommit(testSHA1, map[string][]byte{"README.md": []byte("main")})
	repo.AddCommit(testSHA2, map[string][]byte{"README.md": []byte("rel")})
	repo.AddCommit(testSHA3, map[string][]byte{"README.md": []byte("v2")})
	fake.AddRepo(repo)

	client := newTestClient(fake)
	ctx := context.Background()

	t.Run("default branch", func(t *testing.T) {
		src, err := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo")
		if err != nil {
			t.Fatalf("ParseWebURL: %v", err)
		}
		res, outSrc, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != testSHA1 || res.Kind != scmfetch.RefDefault || outSrc.Ref != "main" {
			t.Errorf("got (%+v, %+v), want sha=%s default main", res, outSrc, testSHA1)
		}
	})

	t.Run("slashed branch", func(t *testing.T) {
		src, err := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GBrelease/2026/q4")
		if err != nil {
			t.Fatalf("ParseWebURL: %v", err)
		}
		res, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != testSHA2 || res.Kind != scmfetch.RefBranch {
			t.Errorf("got %+v, want sha=%s branch", res, testSHA2)
		}
	})

	t.Run("lightweight tag", func(t *testing.T) {
		src, err := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GTv1.0.0")
		if err != nil {
			t.Fatalf("ParseWebURL: %v", err)
		}
		res, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != testSHA2 || res.Kind != scmfetch.RefTag {
			t.Errorf("got %+v, want sha=%s tag", res, testSHA2)
		}
	})

	t.Run("annotated tag uses peeledObjectId", func(t *testing.T) {
		src, err := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GTv2.0.0")
		if err != nil {
			t.Fatalf("ParseWebURL: %v", err)
		}
		res, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != testSHA3 || res.Kind != scmfetch.RefTag {
			t.Errorf("got %+v, want peeled sha=%s tag", res, testSHA3)
		}
	})

	t.Run("commit SHA", func(t *testing.T) {
		src, err := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GC" + testSHA1)
		if err != nil {
			t.Fatalf("ParseWebURL: %v", err)
		}
		res, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != testSHA1 || res.Kind != scmfetch.RefSHA {
			t.Errorf("got %+v, want sha=%s RefSHA", res, testSHA1)
		}
	})

	t.Run("exact ref name beats prefix-matched sibling listed first", func(t *testing.T) {
		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/refs") && r.URL.Query().Get("filter") == "heads/main" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				// Return prefix-matching sibling refs/heads/main-old BEFORE exact refs/heads/main.
				_, _ = w.Write([]byte(`{"count":2,"value":[{"name":"refs/heads/main-old","objectId":"` + testSHA2 + `"},{"name":"refs/heads/main","objectId":"` + testSHA1 + `"}]}`))
				return true
			}
			return false
		})
		defer fake.SetOverride(nil)

		src, err := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GBmain")
		if err != nil {
			t.Fatalf("ParseWebURL: %v", err)
		}
		res, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != testSHA1 {
			t.Fatalf("CommitSHA = %q, want exact match %q (not prefix sibling %q)", res.CommitSHA, testSHA1, testSHA2)
		}
	})

	t.Run("commitId mismatch rejected as KindUpstream", func(t *testing.T) {
		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/commits/"+testSHA1) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"commitId":"` + testSHA2 + `"}`))
				return true
			}
			return false
		})
		defer fake.SetOverride(nil)

		src, err := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GC" + testSHA1)
		if err != nil {
			t.Fatalf("ParseWebURL: %v", err)
		}
		_, _, err = client.ResolveRef(ctx, src, scmfetch.Credential{})
		assertErrorKind(t, err, scmfetch.KindUpstream)
	})
}

func TestListTree_SubPathSizesAndPolicies(t *testing.T) {
	fake := adofake.New()
	defer fake.Close()

	repo := adofake.NewRepo("acme", "proj", "repo")
	repo.Branches["main"] = testSHA1
	c := repo.AddCommit(testSHA1, map[string][]byte{
		"templates/go/main.go": []byte("package main\n"),
		"other/ignore.txt":     []byte("other"),
	})
	c.TreeSHA = testTree
	f := c.Files["templates/go/main.go"]
	f.IncludeSize = true
	c.Files["templates/go/main.go"] = f
	c.Files["templates/go/link"] = adofake.FileEntry{Content: []byte("main.go"), IsSymLink: true}
	c.Files["templates/go/submod"] = adofake.FileEntry{Content: []byte("sub"), Type: "commit"}
	fake.AddRepo(repo)

	client := newTestClient(fake)
	src, err := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?path=/templates/go&version=GBmain")
	if err != nil {
		t.Fatalf("ParseWebURL: %v", err)
	}

	tree, err := client.ListTree(context.Background(), src, testSHA1, scmfetch.Credential{}, testLimits())
	if err != nil {
		t.Fatalf("ListTree: %v", err)
	}
	if len(tree.Files) != 1 || tree.Files[0].Path != "main.go" || tree.Files[0].Size != int64(len("package main\n")) {
		t.Fatalf("ListTree files = %+v, want single main.go with size", tree.Files)
	}
	if tree.Files[0].BlobSHA != adofake.GitBlobSHA([]byte("package main\n")) {
		t.Errorf("BlobSHA = %q, want %q", tree.Files[0].BlobSHA, adofake.GitBlobSHA([]byte("package main\n")))
	}

	// PolicyReject on symlink.
	lim := testLimits()
	lim.OnSymlink = scmfetch.PolicyReject
	_, err = client.ListTree(context.Background(), src, testSHA1, scmfetch.Credential{}, lim)
	assertErrorKind(t, err, scmfetch.KindUnsupportedContent)

	// PolicyReject on submodule.
	lim = testLimits()
	lim.OnSubmodule = scmfetch.PolicyReject
	_, err = client.ListTree(context.Background(), src, testSHA1, scmfetch.Credential{}, lim)
	assertErrorKind(t, err, scmfetch.KindUnsupportedContent)
}

func TestFetchFile_BlobObjectIDAndVerification(t *testing.T) {
	fake := adofake.New()
	defer fake.Close()

	content := []byte("hello from ado blob\n")
	repo := adofake.NewRepo("acme", "proj", "repo")
	repo.Private = true
	repo.AcceptedTokens = []string{"fake-ado-pat-value"}
	repo.Branches["main"] = testSHA1
	repo.AddCommit(testSHA1, map[string][]byte{"dir/hello.txt": content})
	fake.AddRepo(repo)

	client := newTestClient(fake)
	src, _ := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?path=/dir&version=GBmain")
	cred := scmfetch.Credential{Token: "fake-ado-pat-value", Kind: scmfetch.CredSecret, Scope: "azuredevops:secret:abc"}

	var out bytes.Buffer
	file := scmfetch.File{
		Path:    "hello.txt",
		Size:    -1,
		BlobSHA: adofake.GitBlobSHA(content),
	}
	if err := client.FetchFile(context.Background(), src, testSHA1, file, cred, &out); err != nil {
		t.Fatalf("FetchFile: %v", err)
	}
	if out.String() != string(content) {
		t.Errorf("content = %q, want %q", out.String(), string(content))
	}

	// Verify Basic ":PAT" auth and blobs/{objectId}?$format=octetstream endpoint.
	reqs := fake.Requests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(reqs))
	}
	if reqs[0].Authorization != scm.AzureDevOps.APIAuth("fake-ado-pat-value") {
		t.Errorf("Authorization = %q, want Basic :PAT", reqs[0].Authorization)
	}
	if !strings.Contains(reqs[0].Path, "/blobs/"+file.BlobSHA) {
		t.Errorf("Path = %q, want /blobs/%s", reqs[0].Path, file.BlobSHA)
	}

	// Tampered blob bytes served with HTTP 200 for the expected objectId must
	// fail with KindUpstream on BOTH the buffered (Size < 0) and streaming
	// (Size >= 0) verification branches.
	tampered := []byte("TAMPERED ado blob!!")
	if len(tampered) != len(content) {
		tampered = append(tampered, bytes.Repeat([]byte("x"), len(content)-len(tampered))...)
	}
	fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/blobs/"+file.BlobSHA) {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(tampered)
			return true
		}
		return false
	})
	defer fake.SetOverride(nil)

	t.Run("tampered 200 body fails buffered verification (Size < 0)", func(t *testing.T) {
		var out2 bytes.Buffer
		err := client.FetchFile(context.Background(), src, testSHA1, scmfetch.File{
			Path:    "hello.txt",
			Size:    -1,
			BlobSHA: file.BlobSHA,
		}, cred, &out2)
		assertErrorKind(t, err, scmfetch.KindUpstream)
		if out2.Len() != 0 {
			t.Errorf("buffered verification wrote %d bytes before rejecting tampered blob", out2.Len())
		}
	})

	t.Run("tampered 200 body fails streaming verification (Size >= 0)", func(t *testing.T) {
		var out3 bytes.Buffer
		err := client.FetchFile(context.Background(), src, testSHA1, scmfetch.File{
			Path:    "hello.txt",
			Size:    int64(len(content)),
			BlobSHA: file.BlobSHA,
		}, cred, &out3)
		assertErrorKind(t, err, scmfetch.KindUpstream)
	})
}

func TestFetchFolder_ZipAndSecurityInvariants(t *testing.T) {
	t.Run("private repo via legacy visualstudio.com URL", func(t *testing.T) {
		fake := adofake.New()
		defer fake.Close()

		repo := adofake.NewRepo("acme", "proj", "repo")
		repo.Private = true
		repo.AcceptedTokens = []string{"fake-ado-pat-123"}
		repo.Branches["main"] = testSHA1
		repo.AddCommit(testSHA1, map[string][]byte{
			"tmpl/scion-template.yaml": []byte("name: demo\n"),
			"tmpl/scripts/run.sh":      []byte("#!/bin/sh\n"),
		})
		fake.AddRepo(repo)

		reg := scmfetch.NewRegistry(nil)
		adofetch.Register(reg, newTestClient(fake))

		f, src, err := reg.ForURL("https://acme.visualstudio.com/proj/_git/repo?path=/tmpl&version=GBmain")
		if err != nil {
			t.Fatalf("Registry.ForURL: %v", err)
		}

		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		cred := scmfetch.Credential{Token: "fake-ado-pat-123", Kind: scmfetch.CredSecret}
		res, err := f.FetchFolder(context.Background(), src, cred, root, testLimits())
		if err != nil {
			t.Fatalf("FetchFolder: %v", err)
		}
		if res.Strategy != scmfetch.StrategyZip || res.Files != 2 || res.CommitSHA != testSHA1 {
			t.Errorf("FolderResult = %+v, want zip, 2 files, sha=%s", res, testSHA1)
		}
		got, err := os.ReadFile(filepath.Join(dir, "scion-template.yaml"))
		if err != nil || string(got) != "name: demo\n" {
			t.Fatalf("scion-template.yaml = %q, err=%v", string(got), err)
		}
	})

	t.Run("302 sign-in redirect classifies as auth_rejected without contacting vssps or leaking URL/token", func(t *testing.T) {
		fake := adofake.New()
		defer fake.Close()

		vsspsHit := false
		fake.AddHost("spsprodscus1.vssps.visualstudio.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			vsspsHit = true
			w.WriteHeader(http.StatusNonAuthoritativeInfo)
		}))

		repo := adofake.NewRepo("acme", "proj", "repo")
		repo.Private = true
		repo.SignInOnUnauth = true // default SignInStatus 0 -> 302 to spsprodscus1.vssps.visualstudio.com/_signin
		repo.Branches["main"] = testSHA1
		fake.AddRepo(repo)

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GBmain")

		// Anonymous request to private repo -> 302 -> KindAuthRejected.
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		_, err = client.FetchFolder(context.Background(), src, scmfetch.Credential{}, root, testLimits())
		assertErrorKind(t, err, scmfetch.KindAuthRejected)
		if vsspsHit {
			t.Fatal("vssps sign-in host must never be contacted")
		}
		if strings.Contains(err.Error(), "vssps") || strings.Contains(err.Error(), "_signin") {
			t.Errorf("error leaked redirect Location: %q", err.Error())
		}

		// Invalid PAT -> 302 -> KindAuthRejected without leaking PAT or Location.
		const secretPAT = "super-secret-ado-pat-302"
		_, err = client.FetchFolder(context.Background(), src, scmfetch.Credential{Token: secretPAT, Kind: scmfetch.CredSecret}, root, testLimits())
		assertErrorKind(t, err, scmfetch.KindAuthRejected)
		if vsspsHit {
			t.Fatal("vssps sign-in host must never be contacted")
		}
		if strings.Contains(err.Error(), secretPAT) || strings.Contains(err.Error(), "vssps") {
			t.Errorf("error leaked PAT or Location: %q", err.Error())
		}
	})

	t.Run("203 HTML sign-in page classifies as auth_rejected without leaking token", func(t *testing.T) {
		fake := adofake.New()
		defer fake.Close()

		repo := adofake.NewRepo("acme", "proj", "repo")
		repo.Private = true
		repo.SignInOnUnauth = true
		repo.SignInStatus = http.StatusNonAuthoritativeInfo
		repo.Branches["main"] = testSHA1
		fake.AddRepo(repo)

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GBmain")
		const secretPAT = "super-secret-ado-pat-999"
		cred := scmfetch.Credential{Token: secretPAT, Kind: scmfetch.CredSecret}

		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		_, err = client.FetchFolder(context.Background(), src, cred, root, testLimits())
		assertErrorKind(t, err, scmfetch.KindAuthRejected)
		if strings.Contains(err.Error(), secretPAT) {
			t.Errorf("error leaked PAT: %q", err.Error())
		}
	})

	t.Run("203 with non-HTML body classifies as auth_rejected", func(t *testing.T) {
		fake := adofake.New()
		defer fake.Close()

		repo := adofake.NewRepo("acme", "proj", "repo")
		repo.Branches["main"] = testSHA1
		repo.AddCommit(testSHA1, map[string][]byte{"a.txt": []byte("ok")})
		fake.AddRepo(repo)

		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.Contains(r.URL.RawQuery, "format=zip") {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(http.StatusNonAuthoritativeInfo)
				_, _ = w.Write([]byte("PK\x03\x04not-html"))
				return true
			}
			return false
		})

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GBmain")
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		_, err = client.FetchFolder(context.Background(), src, scmfetch.Credential{}, root, testLimits())
		assertErrorKind(t, err, scmfetch.KindAuthRejected)
	})

	t.Run("200 octet-stream with HTML body sniffed as auth_rejected", func(t *testing.T) {
		fake := adofake.New()
		defer fake.Close()

		repo := adofake.NewRepo("acme", "proj", "repo")
		repo.Branches["main"] = testSHA1
		repo.AddCommit(testSHA1, map[string][]byte{"a.txt": []byte("ok")})
		fake.AddRepo(repo)

		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.Contains(r.URL.RawQuery, "format=zip") {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("<!DOCTYPE html><html><body>Sign in</body></html>"))
				return true
			}
			return false
		})

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GBmain")
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		_, err = client.FetchFolder(context.Background(), src, scmfetch.Credential{}, root, testLimits())
		assertErrorKind(t, err, scmfetch.KindAuthRejected)
	})

	t.Run("subfolder zip with unexpected top-level directory fails with KindUnsupportedContent", func(t *testing.T) {
		fake := adofake.New()
		defer fake.Close()

		repo := adofake.NewRepo("acme", "proj", "repo")
		repo.Branches["main"] = testSHA1
		c := repo.AddCommit(testSHA1, map[string][]byte{"a/b/file.txt": []byte("hello")})
		var zbuf bytes.Buffer
		zw := zip.NewWriter(&zbuf)
		ew, err := zw.Create("x/file.txt")
		if err != nil {
			t.Fatalf("zip.Create: %v", err)
		}
		_, _ = ew.Write([]byte("hello"))
		_ = zw.Close()
		c.RawZip = zbuf.Bytes()
		fake.AddRepo(repo)

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?path=/a/b&version=GBmain")
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		_, err = client.FetchFolder(context.Background(), src, scmfetch.Credential{}, root, testLimits())
		assertErrorKind(t, err, scmfetch.KindUnsupportedContent)
	})

	t.Run("incomplete zip missing a listed file fails with KindUpstream and cleans up", func(t *testing.T) {
		fake := adofake.New()
		defer fake.Close()

		repo := adofake.NewRepo("acme", "proj", "repo")
		repo.Branches["main"] = testSHA1
		c := repo.AddCommit(testSHA1, map[string][]byte{
			"present.txt": []byte("ok"),
			"missing.txt": []byte("expected"),
		})
		fe := c.Files["missing.txt"]
		fe.OmitFromZip = true
		c.Files["missing.txt"] = fe
		fake.AddRepo(repo)

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GBmain")
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		_, err = client.FetchFolder(context.Background(), src, scmfetch.Credential{}, root, testLimits())
		assertErrorKind(t, err, scmfetch.KindUpstream)
		entries, _ := os.ReadDir(dir)
		if len(entries) != 0 {
			t.Errorf("expected empty dir after incomplete zip failure, got %d entries", len(entries))
		}
	})

	t.Run("nested subfolder zip strips leaf folder prefix and handles ADO external_attr-0 symlinks", func(t *testing.T) {
		fake := adofake.New()
		defer fake.Close()

		repo := adofake.NewRepo("acme", "proj", "repo")
		repo.Branches["main"] = testSHA1
		c := repo.AddCommit(testSHA1, map[string][]byte{
			"templates/go/main.go": []byte("package main\n"),
		})
		// Live ADO zips pack symlinks with external_attr 0 (regular file containing target).
		c.Files["templates/go/link"] = adofake.FileEntry{
			Content:   []byte("main.go"),
			IsSymLink: true,
		}
		fake.AddRepo(repo)

		client := newTestClient(fake)
		src, err := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?path=/templates/go&version=GBmain")
		if err != nil {
			t.Fatalf("ParseWebURL: %v", err)
		}

		// PolicySkip: skips symlink from listing, tree verification passes, only main.go extracted.
		dir1 := t.TempDir()
		root1, err := os.OpenRoot(dir1)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root1.Close() }()

		lim := testLimits()
		lim.OnSymlink = scmfetch.PolicySkip
		res, err := client.FetchFolder(context.Background(), src, scmfetch.Credential{}, root1, lim)
		if err != nil {
			t.Fatalf("FetchFolder(PolicySkip): %v", err)
		}
		if res.Files != 1 || res.Skipped.Symlinks != 1 {
			t.Errorf("got Files=%d Skipped.Symlinks=%d, want 1, 1", res.Files, res.Skipped.Symlinks)
		}
		if got, err := os.ReadFile(filepath.Join(dir1, "main.go")); err != nil || string(got) != "package main\n" {
			t.Fatalf("main.go = %q, err=%v", string(got), err)
		}
		if _, err := os.Lstat(filepath.Join(dir1, "link")); !os.IsNotExist(err) {
			t.Errorf("symlink should not be written under PolicySkip")
		}

		// PolicyReject: fails with KindUnsupportedContent.
		dir2 := t.TempDir()
		root2, err := os.OpenRoot(dir2)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root2.Close() }()

		lim.OnSymlink = scmfetch.PolicyReject
		_, err = client.FetchFolder(context.Background(), src, scmfetch.Credential{}, root2, lim)
		assertErrorKind(t, err, scmfetch.KindUnsupportedContent)
	})

	t.Run("tampered zip content fails blob verification and cleans up", func(t *testing.T) {
		fake := adofake.New()
		defer fake.Close()

		repo := adofake.NewRepo("acme", "proj", "repo")
		repo.Branches["main"] = testSHA1
		c := repo.AddCommit(testSHA1, map[string][]byte{
			"a.txt": []byte("expected"),
		})
		fe := c.Files["a.txt"]
		fe.ArchiveContent = []byte("tampered")
		c.Files["a.txt"] = fe
		fake.AddRepo(repo)

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GBmain")
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		_, err = client.FetchFolder(context.Background(), src, scmfetch.Credential{}, root, testLimits())
		assertErrorKind(t, err, scmfetch.KindUpstream)
		entries, _ := os.ReadDir(dir)
		if len(entries) != 0 {
			t.Errorf("expected empty dir after failed fetch, got %d entries", len(entries))
		}
	})

	t.Run("zip-slip in zip archive fails and cleans up", func(t *testing.T) {
		fake := adofake.New()
		defer fake.Close()

		repo := adofake.NewRepo("acme", "proj", "repo")
		repo.Branches["main"] = testSHA1
		c := repo.AddCommit(testSHA1, map[string][]byte{"ok.txt": []byte("ok")})
		c.ExtraZipEntries = []adofake.ZipEntry{
			{Name: "../escape.txt", Body: []byte("evil"), Mode: 0o644},
		}
		fake.AddRepo(repo)

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GBmain")
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		_, err = client.FetchFolder(context.Background(), src, scmfetch.Credential{}, root, testLimits())
		assertErrorKind(t, err, scmfetch.KindUnsupportedContent)
		entries, _ := os.ReadDir(dir)
		if len(entries) != 0 {
			t.Errorf("expected empty dir after zip-slip failure, got %d entries", len(entries))
		}
	})

	t.Run("redirect blocked by default no-redirect doer; allowlisted redirect strips Authorization", func(t *testing.T) {
		fake := adofake.New()
		defer fake.Close()

		repo := adofake.NewRepo("acme", "proj", "repo")
		repo.Private = true
		repo.AcceptedTokens = []string{"fake-pat-redir"}
		repo.Branches["main"] = testSHA1
		repo.AddCommit(testSHA1, map[string][]byte{"a.txt": []byte("hello")})
		fake.AddRepo(repo)

		// Default no-redirect doer refuses redirects without contacting target and
		// classifies the redirect as KindAuthRejected without leaking Location.
		evilHit := false
		fake.AddHost("evil.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			evilHit = true
			w.WriteHeader(http.StatusOK)
		}))
		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.Contains(r.URL.RawQuery, "format=zip") {
				http.Redirect(w, r, "https://evil.example.com/archive.zip", http.StatusFound)
				return true
			}
			return false
		})

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://dev.azure.com/acme/proj/_git/repo?version=GBmain")
		cred := scmfetch.Credential{Token: "fake-pat-redir", Kind: scmfetch.CredSecret}
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		_, err = client.FetchFolder(context.Background(), src, cred, root, testLimits())
		assertErrorKind(t, err, scmfetch.KindAuthRejected)
		if evilHit {
			t.Fatal("non-allowlisted redirect host was contacted")
		}
		if strings.Contains(err.Error(), "evil.example.com") {
			t.Errorf("error leaked redirect host: %q", err.Error())
		}

		// When a custom doer allows redirects to an allowlisted CDN host, verify
		// the CDN is actually contacted and NEVER receives Authorization.
		fake.ResetRequests()
		cdnHit := false
		var gotAuthOnRedirect string
		fake.AddHost("cdn.ado.test", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cdnHit = true
			gotAuthOnRedirect = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("not-a-zip"))
		}))
		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.Contains(r.URL.RawQuery, "format=zip") {
				http.Redirect(w, r, "https://cdn.ado.test/archive.zip", http.StatusFound)
				return true
			}
			return false
		})

		client2 := newTestClient(fake, "cdn.ado.test")
		_, _ = client2.FetchFolder(context.Background(), src, cred, root, testLimits())
		if !cdnHit {
			t.Fatal("expected allowlisted CDN redirect target to be contacted")
		}
		if gotAuthOnRedirect != "" {
			t.Fatalf("redirect hop received Authorization header %q, want empty", gotAuthOnRedirect)
		}
	})
}

func TestClassifyStatus_AllCases(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	cred := scmfetch.Credential{Token: "fake-pat", Kind: scmfetch.CredSecret}

	tests := []struct {
		name      string
		status    int
		headers   http.Header
		body      string
		wantKind  scmfetch.Kind
		wantRetry time.Duration
	}{
		{
			name:     "203 HTML sign-in",
			status:   http.StatusNonAuthoritativeInfo,
			headers:  http.Header{"Content-Type": {"text/html; charset=utf-8"}},
			body:     "<!DOCTYPE html><html>Sign in</html>",
			wantKind: scmfetch.KindAuthRejected,
		},
		{
			name:     "302 redirect to vssps _signin",
			status:   http.StatusFound,
			headers:  http.Header{"Location": {"https://spsprodscus1.vssps.visualstudio.com/_signin?realm=dev.azure.com"}},
			wantKind: scmfetch.KindAuthRejected,
		},
		{
			name:     "302 redirect off dev.azure.com",
			status:   http.StatusFound,
			headers:  http.Header{"Location": {"https://other.example.com/login"}},
			wantKind: scmfetch.KindAuthRejected,
		},
		{
			name:     "302 same-host non-signin redirect",
			status:   http.StatusFound,
			headers:  http.Header{"Location": {"https://dev.azure.com/moved"}},
			wantKind: scmfetch.KindUnreachable,
		},
		{
			name:     "200 HTML sign-in with UTF-8 BOM",
			status:   http.StatusOK,
			headers:  http.Header{},
			body:     "\xef\xbb\xbf<!DOCTYPE html><html>Sign in</html>",
			wantKind: scmfetch.KindAuthRejected,
		},
		{
			name:     "401 unauthorized",
			status:   http.StatusUnauthorized,
			wantKind: scmfetch.KindAuthRejected,
		},
		{
			name:     "403 forbidden",
			status:   http.StatusForbidden,
			wantKind: scmfetch.KindForbidden,
		},
		{
			name:      "403 with X-RateLimit-Remaining 0",
			status:    http.StatusForbidden,
			headers:   http.Header{"X-RateLimit-Remaining": {"0"}, "Retry-After": {"45"}},
			wantKind:  scmfetch.KindRateLimited,
			wantRetry: 45 * time.Second,
		},
		{
			name:      "429 with Retry-After",
			status:    http.StatusTooManyRequests,
			headers:   http.Header{"Retry-After": {"30"}},
			wantKind:  scmfetch.KindRateLimited,
			wantRetry: 30 * time.Second,
		},
		{
			name:     "404 HTML unknown org is NotFound",
			status:   http.StatusNotFound,
			headers:  http.Header{"Content-Type": {"text/html"}},
			body:     "<!DOCTYPE html><html>404</html>",
			wantKind: scmfetch.KindNotFound,
		},
		{
			name:      "503 with Retry-After",
			status:    http.StatusServiceUnavailable,
			headers:   http.Header{"Retry-After": {"10"}},
			wantKind:  scmfetch.KindUpstream,
			wantRetry: 10 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			se := adofetch.ClassifyStatus(tc.status, tc.headers, []byte(tc.body), "acme/proj/repo", cred, now)
			if se.Kind != tc.wantKind {
				t.Errorf("Kind = %q, want %q", se.Kind, tc.wantKind)
			}
			if tc.wantRetry > 0 && se.RetryAfter != tc.wantRetry {
				t.Errorf("RetryAfter = %v, want %v", se.RetryAfter, tc.wantRetry)
			}
		})
	}
}

func assertErrorKind(t *testing.T, err error, want scmfetch.Kind) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with kind %q, got nil", want)
	}
	var se *scmfetch.Error
	if !errors.As(err, &se) {
		t.Fatalf("expected *scmfetch.Error, got %T: %v", err, err)
	}
	if se.Kind != want {
		t.Fatalf("Error.Kind = %q, want %q (err: %v)", se.Kind, want, err)
	}
}
