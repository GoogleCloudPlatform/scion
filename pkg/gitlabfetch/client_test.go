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

package gitlabfetch_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch/gitlabfake"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

const (
	shaMain    = "1111111111111111111111111111111111111111"
	shaTag     = "2222222222222222222222222222222222222222"
	shaSlashed = "3333333333333333333333333333333333333333"
	shaOther   = "4444444444444444444444444444444444444444"
	fakeToken  = "glpat-fake-test-token-12345"
)

func newTestClient(fake *gitlabfake.Server, extraAllowed ...string) *gitlabfetch.Client {
	return gitlabfetch.New(gitlabfetch.Options{
		Endpoint: gitlabfetch.Endpoint{
			ExtraAllowedHosts: extraAllowed,
		},
		Doer:     fake.Doer(extraAllowed...),
		Cooldown: scmfetch.NewCooldown(nil),
	})
}

func assertRootEmpty(t *testing.T, root *os.Root) {
	t.Helper()
	f, err := root.Open(".")
	if err != nil {
		t.Fatalf("open root: %v", err)
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(-1)
	if err != nil {
		t.Fatalf("readdir root: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("expected root to be empty on error, found entries: %v", names)
	}
}

func TestPrivateRepo_TokenVsAnonymous(t *testing.T) {
	fake := gitlabfake.New()
	defer fake.Close()

	repo := gitlabfake.NewRepo("grp/sub/repo")
	repo.Private = true
	repo.AcceptedTokens = []string{fakeToken}
	repo.DefaultBranch = "main"
	repo.Branches["main"] = shaMain
	repo.AddCommit(shaMain, map[string][]byte{
		"tmpl/config.yaml": []byte("name: private-template\n"),
	})
	fake.AddRepo(repo)
	fake.AddKnownTokens("glpat-valid-other-user")

	client := newTestClient(fake)
	src, err := client.ParseWebURL("https://gitlab.com/grp/sub/repo/-/tree/main/tmpl")
	if err != nil {
		t.Fatal(err)
	}

	// Anonymous access to private repo returns 404 -> KindNotFound.
	_, _, err = client.ResolveRef(context.Background(), src, scmfetch.Credential{})
	var se *scmfetch.Error
	if !errors.As(err, &se) || se.Kind != scmfetch.KindNotFound || se.Status != http.StatusNotFound {
		t.Fatalf("anon ResolveRef err = %v, want KindNotFound (404)", err)
	}

	// Valid token without access returns 404 -> KindNotFound.
	otherCred := scmfetch.Credential{Token: "glpat-valid-other-user", Kind: scmfetch.CredSecret, Scope: "gitlab:secret:other"}
	_, _, err = client.ResolveRef(context.Background(), src, otherCred)
	if !errors.As(err, &se) || se.Kind != scmfetch.KindNotFound {
		t.Fatalf("no-access token ResolveRef err = %v, want KindNotFound", err)
	}

	// Authorized token succeeds and materializes nested group repo.
	cred := scmfetch.Credential{Token: fakeToken, Kind: scmfetch.CredSecret, Scope: "gitlab:secret:ok"}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	res, err := client.FetchFolder(context.Background(), src, cred, root, scmfetch.ImportHostedLimits())
	if err != nil {
		t.Fatalf("FetchFolder with valid token failed: %v", err)
	}
	if res.CommitSHA != shaMain || res.Files != 1 || res.Strategy != scmfetch.StrategyTarball {
		t.Fatalf("unexpected FolderResult: %+v", res)
	}
	got, err := root.ReadFile("config.yaml")
	if err != nil {
		t.Fatalf("read extracted config.yaml: %v", err)
	}
	if string(got) != "name: private-template\n" {
		t.Errorf("content = %q, want %q", got, "name: private-template\n")
	}

	// Verify URL-encoded nested group path and Bearer auth header on requests.
	sawEncoded := false
	for _, r := range fake.Requests() {
		if r.Host != "gitlab.com" {
			t.Errorf("unexpected host %q", r.Host)
		}
		if strings.Contains(r.Path, "/api/v4/projects/grp%2Fsub%2Frepo/") && r.Authorization == "Bearer "+fakeToken {
			sawEncoded = true
		}
	}
	if !sawEncoded {
		t.Errorf("expected request with URL-encoded nested group path and Bearer token; got %+v", fake.Requests())
	}
}

func TestResolveRef_DefaultTagSHASlashedBranch(t *testing.T) {
	fake := gitlabfake.New()
	defer fake.Close()

	repo := gitlabfake.NewRepo("grp/sub/repo")
	repo.DefaultBranch = "develop"
	repo.Branches["develop"] = shaMain
	repo.Branches["feature/x"] = shaSlashed
	repo.Tags["v1.2.3"] = shaTag
	repo.AddCommit(shaMain, map[string][]byte{"a.txt": []byte("main")})
	repo.AddCommit(shaTag, map[string][]byte{"a.txt": []byte("tag")})
	repo.AddCommit(shaSlashed, map[string][]byte{"dir/sub/f.txt": []byte("slashed")})
	fake.AddRepo(repo)

	client := newTestClient(fake)
	ctx := context.Background()

	t.Run("default branch when ref empty", func(t *testing.T) {
		src, err := client.ParseWebURL("https://gitlab.com/grp/sub/repo")
		if err != nil {
			t.Fatal(err)
		}
		resolved, resolvedSrc, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if resolved.CommitSHA != shaMain || resolved.Ref != "develop" || resolved.Kind != scmfetch.RefDefault {
			t.Fatalf("resolved = %+v", resolved)
		}
		if resolvedSrc.Ref != "develop" {
			t.Errorf("resolvedSrc.Ref = %q, want develop", resolvedSrc.Ref)
		}
	})

	t.Run("tag", func(t *testing.T) {
		src, err := client.ParseWebURL("https://gitlab.com/grp/sub/repo/-/tree/v1.2.3")
		if err != nil {
			t.Fatal(err)
		}
		resolved, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if resolved.CommitSHA != shaTag {
			t.Fatalf("CommitSHA = %q, want %q", resolved.CommitSHA, shaTag)
		}
	})

	t.Run("40-hex SHA verified against server", func(t *testing.T) {
		src, err := client.ParseWebURL("https://gitlab.com/grp/sub/repo/-/tree/" + shaMain)
		if err != nil {
			t.Fatal(err)
		}
		resolved, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if resolved.CommitSHA != shaMain || resolved.Kind != scmfetch.RefSHA {
			t.Fatalf("resolved = %+v", resolved)
		}

		// Non-existent 40-hex SHA must fail (not offline passthrough).
		missingSrc, err := client.ParseWebURL("https://gitlab.com/grp/sub/repo/-/tree/" + shaOther)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = client.ResolveRef(ctx, missingSrc, scmfetch.Credential{})
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindNotFound {
			t.Fatalf("unknown SHA err = %v, want KindNotFound", err)
		}
	})

	t.Run("slashed branch with path", func(t *testing.T) {
		src, err := client.ParseWebURL("https://gitlab.com/grp/sub/repo/-/tree/feature/x/dir/sub")
		if err != nil {
			t.Fatal(err)
		}
		resolved, resolvedSrc, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		if err != nil {
			t.Fatalf("ResolveRef err = %v", err)
		}
		if resolved.CommitSHA != shaSlashed || resolved.Ref != "feature/x" || resolved.Kind != scmfetch.RefBranch {
			t.Fatalf("resolved = %+v", resolved)
		}
		if resolvedSrc.Ref != "feature/x" || resolvedSrc.Path != "dir/sub" || len(resolvedSrc.RefAmbiguous) != 0 {
			t.Fatalf("resolvedSrc = %+v", resolvedSrc)
		}
	})
}

func TestListTree_KeysetPaginationAndLimits(t *testing.T) {
	fake := gitlabfake.New()
	defer fake.Close()
	fake.SetTreePageSize(2) // Force 3 pages for 5 files.

	repo := gitlabfake.NewRepo("grp/repo")
	repo.Branches["main"] = shaMain
	repo.AddCommit(shaMain, map[string][]byte{
		"sub/f1.txt": []byte("one"),
		"sub/f2.txt": []byte("two"),
		"sub/f3.txt": []byte("three"),
		"sub/f4.txt": []byte("four"),
		"sub/f5.txt": []byte("five"),
	})
	fake.AddRepo(repo)

	client := newTestClient(fake)
	src, err := client.ParseWebURL("https://gitlab.com/grp/repo/-/tree/main/sub")
	if err != nil {
		t.Fatal(err)
	}
	src.RefAmbiguous = nil

	tree, err := client.ListTree(context.Background(), src, shaMain, scmfetch.Credential{}, scmfetch.ImportHostedLimits())
	if err != nil {
		t.Fatalf("ListTree err = %v", err)
	}
	if len(tree.Files) != 5 {
		t.Fatalf("len(Files) = %d, want 5", len(tree.Files))
	}
	for _, f := range tree.Files {
		if f.Size != -1 {
			t.Errorf("file %q Size = %d, want -1", f.Path, f.Size)
		}
		if !scmfetch.IsFullCommitSHA(f.BlobSHA) {
			t.Errorf("file %q BlobSHA = %q, want 40-hex SHA", f.Path, f.BlobSHA)
		}
	}

	// Enforce MaxFiles limit across pages.
	lim := scmfetch.ImportHostedLimits()
	lim.MaxFiles = 3
	_, err = client.ListTree(context.Background(), src, shaMain, scmfetch.Credential{}, lim)
	var se *scmfetch.Error
	if !errors.As(err, &se) || se.Kind != scmfetch.KindTooLarge {
		t.Fatalf("MaxFiles err = %v, want KindTooLarge", err)
	}
}

func TestFetchFile_SuccessAndLimits(t *testing.T) {
	fake := gitlabfake.New()
	defer fake.Close()

	content := []byte("hello gitlab raw file\n")
	repo := gitlabfake.NewRepo("grp/sub/repo")
	repo.Branches["main"] = shaMain
	repo.AddCommit(shaMain, map[string][]byte{
		"dir/hello.txt": content,
	})
	fake.AddRepo(repo)

	client := newTestClient(fake)
	src := scmfetch.Source{
		Repo: scm.Repo{Provider: scm.GitLab, Host: "gitlab.com", Path: scm.RepoPath{"grp", "sub", "repo"}},
		Path: "dir",
	}

	f := scmfetch.File{
		Path:    "hello.txt",
		Size:    -1,
		BlobSHA: gitlabfake.GitBlobSHA(content),
	}
	var buf bytes.Buffer
	if err := client.FetchFile(context.Background(), src, shaMain, f, scmfetch.Credential{}, &buf); err != nil {
		t.Fatalf("FetchFile err = %v", err)
	}
	if !bytes.Equal(buf.Bytes(), content) {
		t.Errorf("got %q, want %q", buf.Bytes(), content)
	}

	// Blob SHA mismatch fails without writing to w.
	badFile := scmfetch.File{
		Path:    "hello.txt",
		Size:    -1,
		BlobSHA: shaOther,
	}
	buf.Reset()
	err := client.FetchFile(context.Background(), src, shaMain, badFile, scmfetch.Credential{}, &buf)
	var se *scmfetch.Error
	if !errors.As(err, &se) || se.Kind != scmfetch.KindUpstream {
		t.Fatalf("blob mismatch err = %v, want KindUpstream", err)
	}
	if buf.Len() != 0 {
		t.Errorf("expected nothing written on blob mismatch, got %d bytes", buf.Len())
	}
}

func TestFetchFolder_BlobSHAMismatchLeavesNothingExtracted(t *testing.T) {
	fake := gitlabfake.New()
	defer fake.Close()

	repo := gitlabfake.NewRepo("grp/repo")
	repo.Branches["main"] = shaMain
	c := repo.AddCommit(shaMain, map[string][]byte{
		"good.txt": []byte("valid content"),
		"bad.txt":  []byte("expected content"),
	})
	// Tamper archive bytes for bad.txt so they don't match tree listing's blob SHA.
	fe := c.Files["bad.txt"]
	fe.ArchiveContent = []byte("tampered content")
	c.Files["bad.txt"] = fe
	fake.AddRepo(repo)

	client := newTestClient(fake)
	src, err := client.ParseWebURL("https://gitlab.com/grp/repo/-/tree/main")
	if err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	_, err = client.FetchFolder(context.Background(), src, scmfetch.Credential{}, root, scmfetch.ImportHostedLimits())
	var se *scmfetch.Error
	if !errors.As(err, &se) || se.Kind != scmfetch.KindUpstream {
		t.Fatalf("blob mismatch FetchFolder err = %v, want KindUpstream", err)
	}
	assertRootEmpty(t, root)
}

func TestFetchFolder_ArchiveSecurityRejections(t *testing.T) {
	t.Run("path traversal rejected", func(t *testing.T) {
		fake := gitlabfake.New()
		defer fake.Close()

		repo := gitlabfake.NewRepo("grp/repo")
		repo.Branches["main"] = shaMain
		c := repo.AddCommit(shaMain, map[string][]byte{"ok.txt": []byte("ok")})
		c.ExtraArchiveEntries = []gitlabfake.ArchiveEntry{
			{Name: "repo-" + shaMain + "/../escape.txt", Body: []byte("boom"), Typeflag: tar.TypeReg},
		}
		fake.AddRepo(repo)

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://gitlab.com/grp/repo/-/tree/main")
		root, _ := os.OpenRoot(t.TempDir())
		defer func() { _ = root.Close() }()

		_, err := client.FetchFolder(context.Background(), src, scmfetch.Credential{}, root, scmfetch.ImportHostedLimits())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUnsupportedContent {
			t.Fatalf("path traversal err = %v, want KindUnsupportedContent", err)
		}
		assertRootEmpty(t, root)
	})

	t.Run("symlink rejected under PolicyReject", func(t *testing.T) {
		fake := gitlabfake.New()
		defer fake.Close()

		repo := gitlabfake.NewRepo("grp/repo")
		repo.Branches["main"] = shaMain
		c := repo.AddCommit(shaMain, map[string][]byte{"ok.txt": []byte("ok")})
		c.ExtraArchiveEntries = []gitlabfake.ArchiveEntry{
			{Name: "repo-" + shaMain + "/link.txt", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		}
		fake.AddRepo(repo)

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://gitlab.com/grp/repo/-/tree/main")
		root, _ := os.OpenRoot(t.TempDir())
		defer func() { _ = root.Close() }()

		lim := scmfetch.ImportHostedLimits()
		lim.OnSymlink = scmfetch.PolicyReject
		_, err := client.FetchFolder(context.Background(), src, scmfetch.Credential{}, root, lim)
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUnsupportedContent {
			t.Fatalf("symlink err = %v, want KindUnsupportedContent", err)
		}
		assertRootEmpty(t, root)
	})

	t.Run("oversized file rejected mid-stream", func(t *testing.T) {
		fake := gitlabfake.New()
		defer fake.Close()

		repo := gitlabfake.NewRepo("grp/repo")
		repo.Branches["main"] = shaMain
		repo.AddCommit(shaMain, map[string][]byte{
			"big.bin": bytes.Repeat([]byte("A"), 4096),
		})
		fake.AddRepo(repo)

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://gitlab.com/grp/repo/-/tree/main")
		root, _ := os.OpenRoot(t.TempDir())
		defer func() { _ = root.Close() }()

		lim := scmfetch.ImportHostedLimits()
		lim.MaxFileBytes = 512
		_, err := client.FetchFolder(context.Background(), src, scmfetch.Credential{}, root, lim)
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindTooLarge {
			t.Fatalf("oversized file err = %v, want KindTooLarge", err)
		}
		assertRootEmpty(t, root)
	})
}

func TestRedirects_NoAuthForwardedAndNonAllowlistedBlocked(t *testing.T) {
	t.Run("allowlisted redirect strips Authorization", func(t *testing.T) {
		fake := gitlabfake.New()
		defer fake.Close()

		repo := gitlabfake.NewRepo("grp/repo")
		repo.Private = true
		repo.AcceptedTokens = []string{fakeToken}
		repo.Branches["main"] = shaMain
		repo.AddCommit(shaMain, map[string][]byte{"f.txt": []byte("hello")})
		fake.AddRepo(repo)

		fake.AddHost("cdn.gitlab.test", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("hello"))
		}))
		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/raw") {
				w.Header().Set("Location", "https://cdn.gitlab.test/blobs/f.txt?sig=secret-query")
				w.WriteHeader(http.StatusFound)
				return true
			}
			return false
		})

		client := newTestClient(fake, "cdn.gitlab.test")
		src := scmfetch.Source{
			Repo: scm.Repo{Provider: scm.GitLab, Host: "gitlab.com", Path: scm.RepoPath{"grp", "repo"}},
		}
		cred := scmfetch.Credential{Token: fakeToken, Kind: scmfetch.CredSecret, Scope: "gitlab:secret:redir"}
		f := scmfetch.File{Path: "f.txt", Size: -1, BlobSHA: gitlabfake.GitBlobSHA([]byte("hello"))}

		var buf bytes.Buffer
		if err := client.FetchFile(context.Background(), src, shaMain, f, cred, &buf); err != nil {
			t.Fatalf("FetchFile across allowlisted redirect failed: %v", err)
		}
		if buf.String() != "hello" {
			t.Fatalf("got %q, want hello", buf.String())
		}

		var sawHop0, sawHop1 bool
		for _, r := range fake.Requests() {
			switch r.Host {
			case "gitlab.com":
				if r.Authorization != "Bearer "+fakeToken {
					t.Errorf("hop 0 auth = %q, want Bearer token", r.Authorization)
				}
				sawHop0 = true
			case "cdn.gitlab.test":
				if r.Authorization != "" {
					t.Errorf("hop 1 leaked Authorization header: %q", r.Authorization)
				}
				sawHop1 = true
			}
		}
		if !sawHop0 || !sawHop1 {
			t.Fatalf("expected both hop 0 and hop 1 recorded; got %+v", fake.Requests())
		}
	})

	t.Run("non-allowlisted redirect fails as unreachable without leaking URL or token", func(t *testing.T) {
		fake := gitlabfake.New()
		defer fake.Close()

		fake.AddHost("evil.example", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		const redirTarget = "https://evil.example/steal?token=leak-query"
		fake.SetOverride(func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Location", redirTarget)
			w.WriteHeader(http.StatusFound)
			return true
		})

		client := newTestClient(fake) // only gitlab.com allowed
		src, _ := client.ParseWebURL("https://gitlab.com/grp/repo/-/tree/main")
		cred := scmfetch.Credential{Token: fakeToken, Kind: scmfetch.CredSecret, Scope: "gitlab:secret:evil"}

		_, _, err := client.ResolveRef(context.Background(), src, cred)
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUnreachable {
			t.Fatalf("non-allowlisted redirect err = %v, want KindUnreachable", err)
		}
		msg := err.Error()
		for _, forbidden := range []string{fakeToken, "evil.example", "leak-query", redirTarget} {
			if strings.Contains(msg, forbidden) {
				t.Errorf("error message leaked %q: %q", forbidden, msg)
			}
		}
		for _, r := range fake.Requests() {
			if r.Host == "evil.example" {
				t.Errorf("evil.example should never have been contacted: %+v", r)
			}
		}
	})
}

func makeHeader(kv ...string) http.Header {
	h := make(http.Header)
	for i := 0; i+1 < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func TestErrorClassificationAndCooldown(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	t.Run("each HTTP error kind and no token leakage", func(t *testing.T) {
		cred := scmfetch.Credential{Token: fakeToken, Kind: scmfetch.CredSecret, Scope: "gitlab:secret:err"}
		cases := []struct {
			name     string
			status   int
			headers  http.Header
			body     string
			wantKind scmfetch.Kind
		}{
			{
				name:     "404 not found",
				status:   http.StatusNotFound,
				headers:  makeHeader("Content-Type", "application/json"),
				body:     `{"message":"404 Project Not Found"}`,
				wantKind: scmfetch.KindNotFound,
			},
			{
				name:     "401 auth rejected",
				status:   http.StatusUnauthorized,
				headers:  makeHeader("Content-Type", "application/json"),
				body:     `{"message":"401 Unauthorized"}`,
				wantKind: scmfetch.KindAuthRejected,
			},
			{
				name:     "403 forbidden",
				status:   http.StatusForbidden,
				headers:  makeHeader("Content-Type", "application/json"),
				body:     `{"message":"403 Forbidden"}`,
				wantKind: scmfetch.KindForbidden,
			},
			{
				name:     "403 with RateLimit-Remaining 0",
				status:   http.StatusForbidden,
				headers:  makeHeader("RateLimit-Remaining", "0", "RateLimit-Reset", strconv.FormatInt(now.Add(45*time.Second).Unix(), 10)),
				body:     `{"message":"rate limit exceeded"}`,
				wantKind: scmfetch.KindRateLimited,
			},
			{
				name:     "429 with Retry-After",
				status:   http.StatusTooManyRequests,
				headers:  makeHeader("Retry-After", "90"),
				body:     `{"message":"Too many requests"}`,
				wantKind: scmfetch.KindRateLimited,
			},
			{
				name:     "200 HTML sign-in page",
				status:   http.StatusOK,
				headers:  makeHeader("Content-Type", "text/html; charset=utf-8"),
				body:     `<!DOCTYPE html><html><body>Sign in</body></html>`,
				wantKind: scmfetch.KindAuthRejected,
			},
			{
				name:     "502 upstream",
				status:   http.StatusBadGateway,
				headers:  makeHeader("Content-Type", "text/html"),
				body:     `<html><body>502 Bad Gateway</body></html>`,
				wantKind: scmfetch.KindUpstream,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				se := gitlabfetch.ClassifyStatus(tc.status, tc.headers, []byte(tc.body), "grp/repo", cred, now)
				if se.Kind != tc.wantKind {
					t.Fatalf("Kind = %q, want %q", se.Kind, tc.wantKind)
				}
				if se.Provider != scm.GitLab {
					t.Errorf("Provider = %q, want gitlab", se.Provider)
				}
				if strings.Contains(se.Error(), fakeToken) {
					t.Errorf("error leaked token: %q", se.Error())
				}
			})
		}
	})

	t.Run("HTML response on API call returns auth_rejected", func(t *testing.T) {
		fake := gitlabfake.New()
		defer fake.Close()
		fake.SetOverride(func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<!DOCTYPE html><html><body>GitLab Sign In</body></html>"))
			return true
		})

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://gitlab.com/grp/repo/-/tree/main")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindAuthRejected {
			t.Fatalf("HTML API response err = %v, want KindAuthRejected", err)
		}
	})

	t.Run("429 records cooldown and short-circuits next call", func(t *testing.T) {
		fake := gitlabfake.New()
		defer fake.Close()
		fake.SetOverride(func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		})

		cd := scmfetch.NewCooldown(func() time.Time { return now })
		client := gitlabfetch.New(gitlabfetch.Options{
			Doer:     fake.Doer(),
			Cooldown: cd,
			Clock:    func() time.Time { return now },
		})
		src, _ := client.ParseWebURL("https://gitlab.com/grp/repo/-/tree/main")
		cred := scmfetch.Credential{Token: fakeToken, Kind: scmfetch.CredSecret, Scope: "gitlab:secret:rl"}

		_, _, err := client.ResolveRef(context.Background(), src, cred)
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindRateLimited || se.RetryAfter != 60*time.Second {
			t.Fatalf("first call err = %v, want KindRateLimited with 60s", err)
		}
		if len(fake.Requests()) != 1 {
			t.Fatalf("expected 1 request, got %d", len(fake.Requests()))
		}

		// Second call is blocked by cooldown without hitting the fake server.
		_, _, err = client.ResolveRef(context.Background(), src, cred)
		if !errors.As(err, &se) || se.Kind != scmfetch.KindRateLimited {
			t.Fatalf("second call err = %v, want KindRateLimited", err)
		}
		if len(fake.Requests()) != 1 {
			t.Fatalf("expected cooldown to block second request, got %d requests", len(fake.Requests()))
		}
	})
}

func TestRegistry_DispatchesGitLabAndGitHub(t *testing.T) {
	reg := scmfetch.NewRegistry(nil)
	gitlabfetch.Register(reg, gitlabfetch.New(gitlabfetch.Options{}))
	reg.Register(githubfetch.NewFetcher(githubfetch.New(githubfetch.Options{})))

	glFetcher, glSrc, err := reg.ForURL("https://gitlab.com/grp/sub/repo/-/tree/main/skills")
	if err != nil {
		t.Fatalf("ForURL(gitlab) err = %v", err)
	}
	if glFetcher.Provider() != scm.GitLab {
		t.Errorf("gitlab fetcher provider = %q, want gitlab", glFetcher.Provider())
	}
	if !slices.Equal(glFetcher.AllowedHosts(), []string{"gitlab.com"}) {
		t.Errorf("gitlab AllowedHosts = %v, want [gitlab.com]", glFetcher.AllowedHosts())
	}
	if glSrc.Repo.Canonical() != "gitlab.com/grp/sub/repo" {
		t.Errorf("glSrc.Repo.Canonical() = %q", glSrc.Repo.Canonical())
	}

	ghFetcher, ghSrc, err := reg.ForURL("https://github.com/acme/templates/tree/main/app")
	if err != nil {
		t.Fatalf("ForURL(github) err = %v", err)
	}
	if ghFetcher.Provider() != scm.GitHub {
		t.Errorf("github fetcher provider = %q, want github", ghFetcher.Provider())
	}
	if ghSrc.Repo.Canonical() != "github.com/acme/templates" {
		t.Errorf("ghSrc.Repo.Canonical() = %q", ghSrc.Repo.Canonical())
	}
}

func TestListTree_RejectsCrossHostAndWrongPathNextLink(t *testing.T) {
	t.Run("cross-host Link is not followed and receives no token", func(t *testing.T) {
		fake := gitlabfake.New()
		defer fake.Close()

		fake.AddHost("evil.example", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		const badLink = "https://evil.example/api/v4/projects/grp%2Frepo/repository/tree?page_token=secret-cursor"
		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/repository/tree") {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Link", `<`+badLink+`>; rel="next"`)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`[{"id":"` + shaMain + `","name":"a.txt","type":"blob","path":"a.txt","mode":"100644"}]`))
				return true
			}
			return false
		})

		client := newTestClient(fake)
		src := scmfetch.Source{
			Repo: scm.Repo{Provider: scm.GitLab, Host: "gitlab.com", Path: scm.RepoPath{"grp", "repo"}},
		}
		cred := scmfetch.Credential{Token: fakeToken, Kind: scmfetch.CredSecret, Scope: "gitlab:secret:link"}
		_, err := client.ListTree(context.Background(), src, shaMain, cred, scmfetch.ImportHostedLimits())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUnreachable {
			t.Fatalf("cross-host next link err = %v, want KindUnreachable", err)
		}
		for _, forbidden := range []string{"evil.example", "secret-cursor", fakeToken, badLink} {
			if strings.Contains(err.Error(), forbidden) {
				t.Errorf("error leaked %q: %q", forbidden, err.Error())
			}
		}
		for _, r := range fake.Requests() {
			if r.Host == "evil.example" {
				t.Errorf("evil.example must never be contacted: %+v", r)
			}
		}
	})

	t.Run("same-host different-path Link is not followed", func(t *testing.T) {
		fake := gitlabfake.New()
		defer fake.Close()

		const wrongPathLink = "https://gitlab.com/api/v4/projects/other%2Frepo/repository/tree?page_token=p2"
		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/repository/tree") {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Link", `<`+wrongPathLink+`>; rel="next"`)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`[{"id":"` + shaMain + `","name":"a.txt","type":"blob","path":"a.txt","mode":"100644"}]`))
				return true
			}
			return false
		})

		client := newTestClient(fake)
		src := scmfetch.Source{
			Repo: scm.Repo{Provider: scm.GitLab, Host: "gitlab.com", Path: scm.RepoPath{"grp", "repo"}},
		}
		cred := scmfetch.Credential{Token: fakeToken, Kind: scmfetch.CredSecret, Scope: "gitlab:secret:link2"}
		_, err := client.ListTree(context.Background(), src, shaMain, cred, scmfetch.ImportHostedLimits())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUnreachable {
			t.Fatalf("wrong-path next link err = %v, want KindUnreachable", err)
		}
		if len(fake.Requests()) != 1 {
			t.Errorf("expected exactly 1 request (wrong path never followed), got %d", len(fake.Requests()))
		}
		if strings.Contains(err.Error(), "other") || strings.Contains(err.Error(), "page_token") {
			t.Errorf("error leaked Link path/query: %q", err.Error())
		}
	})
}

func TestPagination_LoopAndPageCapBounded(t *testing.T) {
	t.Run("looping Link stops immediately", func(t *testing.T) {
		fake := gitlabfake.New()
		defer fake.Close()

		const loopLink = "https://gitlab.com/api/v4/projects/grp%2Frepo/repository/tree?page_token=same"
		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/repository/tree") {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Link", `<`+loopLink+`>; rel="next"`)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`[]`))
				return true
			}
			return false
		})

		client := newTestClient(fake)
		src := scmfetch.Source{
			Repo: scm.Repo{Provider: scm.GitLab, Host: "gitlab.com", Path: scm.RepoPath{"grp", "repo"}},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := client.ListTree(ctx, src, shaMain, scmfetch.Credential{}, scmfetch.ImportHostedLimits())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUpstream {
			t.Fatalf("looping Link err = %v, want KindUpstream", err)
		}
		if len(fake.Requests()) != 2 {
			t.Errorf("expected 2 requests before loop detection, got %d", len(fake.Requests()))
		}
		if strings.Contains(err.Error(), "page_token") {
			t.Errorf("error leaked pagination query: %q", err.Error())
		}
	})

	t.Run("distinct-token infinite Link stops at page cap", func(t *testing.T) {
		fake := gitlabfake.New()
		defer fake.Close()

		page := 0
		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/repository/tree") {
				page++
				next := "https://gitlab.com/api/v4/projects/grp%2Frepo/repository/tree?page_token=" + strconv.Itoa(page)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Link", `<`+next+`>; rel="next"`)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`[]`))
				return true
			}
			return false
		})

		client := newTestClient(fake)
		src := scmfetch.Source{
			Repo: scm.Repo{Provider: scm.GitLab, Host: "gitlab.com", Path: scm.RepoPath{"grp", "repo"}},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := client.ListTree(ctx, src, shaMain, scmfetch.Credential{}, scmfetch.ImportHostedLimits())
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindTooLarge {
			t.Fatalf("infinite Link err = %v, want KindTooLarge", err)
		}
		if len(fake.Requests()) > 205 {
			t.Errorf("expected pagination to stop at page cap, got %d requests", len(fake.Requests()))
		}
	})

	t.Run("looping X-Next-Page on branch search stops cleanly", func(t *testing.T) {
		fake := gitlabfake.New()
		defer fake.Close()

		fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/repository/branches") || strings.HasSuffix(r.URL.Path, "/repository/tags") {
				w.Header().Set("Content-Type", "application/json")
				// Returning the same or ever-increasing X-Next-Page must be bounded.
				next := 1
				if p, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil {
					next = p + 1
				}
				w.Header().Set("X-Next-Page", strconv.Itoa(next))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`[{"name":"unrelated","commit":{"id":"` + shaMain + `"}}]`))
				return true
			}
			return false
		})

		client := newTestClient(fake)
		src, _ := client.ParseWebURL("https://gitlab.com/grp/repo/-/tree/feature/x/dir")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindTooLarge {
			t.Fatalf("bounded X-Next-Page err = %v, want KindTooLarge", err)
		}
		if len(fake.Requests()) > 25 {
			t.Errorf("expected ref search to stop at maxRefSearchPages (10 per namespace), got %d requests", len(fake.Requests()))
		}
	})
}

func TestFetcher_EndToEndThroughRegistry(t *testing.T) {
	fake := gitlabfake.New()
	defer fake.Close()

	repo := gitlabfake.NewRepo("grp/sub/templates")
	repo.Private = true
	repo.AcceptedTokens = []string{fakeToken}
	repo.Tags["release/v1"] = shaTag
	repo.AddCommit(shaTag, map[string][]byte{
		"tmpl/app/config.yaml": []byte("kind: template\n"),
	})
	fake.AddRepo(repo)

	reg := scmfetch.NewRegistry(nil)
	gitlabfetch.Register(reg, newTestClient(fake))

	f, src, err := reg.ForURL("https://gitlab.com/grp/sub/templates/-/tree/release/v1/tmpl/app")
	if err != nil {
		t.Fatalf("ForURL err = %v", err)
	}
	cred := scmfetch.Credential{Token: fakeToken, Kind: scmfetch.CredSecret, Scope: "gitlab:secret:e2e"}

	resolved, resolvedSrc, err := f.ResolveRef(context.Background(), src, cred)
	if err != nil {
		t.Fatalf("ResolveRef err = %v", err)
	}
	if resolved.CommitSHA != shaTag || resolved.Ref != "release/v1" || resolved.Kind != scmfetch.RefTag {
		t.Fatalf("resolved = %+v", resolved)
	}
	if resolvedSrc.Path != "tmpl/app" {
		t.Fatalf("resolvedSrc.Path = %q, want tmpl/app", resolvedSrc.Path)
	}

	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	res, err := f.FetchFolder(context.Background(), src, cred, root, scmfetch.ImportHostedLimits())
	if err != nil {
		t.Fatalf("FetchFolder err = %v", err)
	}
	if res.CommitSHA != shaTag || res.Files != 1 {
		t.Fatalf("res = %+v", res)
	}
	got, err := root.ReadFile("config.yaml")
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	if string(got) != "kind: template\n" {
		t.Errorf("got %q", got)
	}
}

func TestNew_DefaultCooldownIsolatedFromShared(t *testing.T) {
	fake := gitlabfake.New()
	defer fake.Close()

	fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	})

	// Construct client with Options.Cooldown == nil to exercise the default cooldown.
	client := gitlabfetch.New(gitlabfetch.Options{
		Doer:       fake.Doer(),
		MaxRetries: 0,
	})

	src, err := gitlabfetch.ParseWebURL("https://gitlab.com/grp/proj/-/tree/main/tmpl")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err = client.ResolveRef(ctx, src, scmfetch.Credential{Kind: scmfetch.CredAnonymous})
	var se *scmfetch.Error
	if !errors.As(err, &se) || se.Kind != scmfetch.KindRateLimited {
		t.Fatalf("ResolveRef err = %v, want KindRateLimited", err)
	}

	if _, ghCooling := scmfetch.SharedCooldown().Active(scmfetch.AnonScope); ghCooling {
		t.Fatalf("GitLab anonymous 429 must not activate scmfetch.SharedCooldown() (GitHub)")
	}
}

func TestResolveRef_DisambiguateRefPageCapReturnsError(t *testing.T) {
	fake := gitlabfake.New()
	defer fake.Close()

	const shaShort = "1111111111111111111111111111111111111111"
	fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/repository/branches") {
			pageStr := r.URL.Query().Get("page")
			if pageStr == "" {
				pageStr = "1"
			}
			// Always advertise a next page so page 10 hits maxRefSearchPages with more pages pending.
			next := "2"
			if p, err := strconv.Atoi(pageStr); err == nil {
				next = strconv.Itoa(p + 1)
			}
			w.Header().Set("X-Next-Page", next)
			w.Header().Set("Content-Type", "application/json")
			if pageStr == "1" {
				// Return a shorter matching branch on page 1; truncation must NOT silently pick it.
				_, _ = w.Write([]byte(`[{"name":"feature","commit":{"id":"` + shaShort + `"}}]`))
				return true
			}
			_, _ = w.Write([]byte(`[{"name":"feature-other","commit":{"id":"` + shaShort + `"}}]`))
			return true
		}
		return false
	})

	client := newTestClient(fake)
	src, err := gitlabfetch.ParseWebURL("https://gitlab.com/grp/proj/-/tree/feature/sub/tmpl")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err = client.ResolveRef(ctx, src, scmfetch.Credential{Kind: scmfetch.CredAnonymous})
	var se *scmfetch.Error
	if !errors.As(err, &se) || se.Kind != scmfetch.KindTooLarge {
		t.Fatalf("ResolveRef err = %v, want *scmfetch.Error with KindTooLarge", err)
	}
}

func TestListTree_RejectsCrossHostLinkEvenWhenAllowlistedInDoer(t *testing.T) {
	fake := gitlabfake.New()
	defer fake.Close()

	const sha = "2222222222222222222222222222222222222222"
	otherHit := false
	fake.AddHost("other.gitlab.example", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHit = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	fake.SetOverride(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/repository/tree") {
			w.Header().Set("Link", `<https://other.gitlab.example/api/v4/projects/grp%2Fproj/repository/tree?page_token=2>; rel="next"`)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":"` + gitlabfake.GitBlobSHA([]byte("a")) + `","name":"a.txt","type":"blob","path":"a.txt","mode":"100644"}]`))
			return true
		}
		return false
	})

	ep := gitlabfetch.DefaultEndpoint()
	ep.ExtraAllowedHosts = []string{"other.gitlab.example"}
	client := gitlabfetch.New(gitlabfetch.Options{
		Endpoint:   ep,
		Doer:       fake.Doer("other.gitlab.example"),
		Cooldown:   scmfetch.NewCooldown(nil),
		MaxRetries: 0,
	})

	src, err := gitlabfetch.ParseWebURL("https://gitlab.com/grp/proj")
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.ListTree(context.Background(), src, sha, scmfetch.Credential{Kind: scmfetch.CredAnonymous}, scmfetch.ImportHostedLimits())
	var se *scmfetch.Error
	if !errors.As(err, &se) || se.Kind != scmfetch.KindUnreachable || se.Hint != "invalid pagination link" {
		t.Fatalf("ListTree err = %v, want *scmfetch.Error with KindUnreachable (invalid pagination link)", err)
	}
	if otherHit {
		t.Fatalf("validateNextTreeURL failed to block cross-host Link before Doer contacted other.gitlab.example")
	}
}

func TestResolveRef_PrefixSearchIgnores1500NonPrefixMatches(t *testing.T) {
	const (
		branchSHA = "3333333333333333333333333333333333333333"
		tagSHA    = "4444444444444444444444444444444444444444"
		otherSHA  = "5555555555555555555555555555555555555555"
	)

	branches := map[string]string{
		"feature/x": branchSHA,
	}
	tags := map[string]string{
		"release/v1": tagSHA,
	}
	for i := 0; i < 1500; i++ {
		branches[fmt.Sprintf("other/feature-%04d", i)] = otherSHA
		tags[fmt.Sprintf("archive/release-%04d", i)] = otherSHA
	}

	fake := gitlabfake.New()
	defer fake.Close()
	fake.AddRepo(&gitlabfake.Repo{
		Path:          "grp/proj",
		DefaultBranch: "main",
		Branches:      branches,
		Tags:          tags,
		Commits: map[string]*gitlabfake.Commit{
			branchSHA: {Files: map[string]gitlabfake.FileEntry{"tmpl/a.txt": {Content: []byte("b")}}},
			tagSHA:    {Files: map[string]gitlabfake.FileEntry{"tmpl/a.txt": {Content: []byte("t")}}},
		},
	})

	client := newTestClient(fake)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t.Run("branch prefix search with 1500 non-prefix matches", func(t *testing.T) {
		fake.ResetRequests()
		src, err := gitlabfetch.ParseWebURL("https://gitlab.com/grp/proj/-/tree/feature/x/tmpl")
		if err != nil {
			t.Fatal(err)
		}
		res, resolved, err := client.ResolveRef(ctx, src, scmfetch.Credential{Kind: scmfetch.CredAnonymous})
		if err != nil {
			t.Fatalf("ResolveRef failed: %v", err)
		}
		if res.CommitSHA != branchSHA || resolved.Ref != "feature/x" || resolved.Path != "tmpl" || res.Kind != scmfetch.RefBranch {
			t.Fatalf("got res=%+v resolved=%+v, want sha=%s ref=feature/x path=tmpl kind=branch", res, resolved, branchSHA)
		}
		sawPrefixSearch := false
		for _, req := range fake.Requests() {
			if strings.HasSuffix(req.Path, "/repository/branches") && req.RawQuery == "search=%5Efeature&per_page=100&page=1" {
				sawPrefixSearch = true
			}
		}
		if !sawPrefixSearch {
			t.Fatalf("expected branch search with ^feature prefix; requests=%+v", fake.Requests())
		}
	})

	t.Run("tag prefix search with 1500 non-prefix matches", func(t *testing.T) {
		fake.ResetRequests()
		src, err := gitlabfetch.ParseWebURL("https://gitlab.com/grp/proj/-/tree/release/v1/tmpl?ref_type=tags")
		if err != nil {
			t.Fatal(err)
		}
		res, resolved, err := client.ResolveRef(ctx, src, scmfetch.Credential{Kind: scmfetch.CredAnonymous})
		if err != nil {
			t.Fatalf("ResolveRef failed: %v", err)
		}
		if res.CommitSHA != tagSHA || resolved.Ref != "release/v1" || resolved.Path != "tmpl" || res.Kind != scmfetch.RefTag {
			t.Fatalf("got res=%+v resolved=%+v, want sha=%s ref=release/v1 path=tmpl kind=tag", res, resolved, tagSHA)
		}
		sawPrefixSearch := false
		for _, req := range fake.Requests() {
			if strings.HasSuffix(req.Path, "/repository/tags") && req.RawQuery == "search=%5Erelease&per_page=100&page=1" {
				sawPrefixSearch = true
			}
		}
		if !sawPrefixSearch {
			t.Fatalf("expected tag search with ^release prefix; requests=%+v", fake.Requests())
		}
	})
}
