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

package scmfetch_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1" //nolint:gosec // git blob object IDs are SHA-1
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

func TestLimitsPresets(t *testing.T) {
	for _, tc := range []struct {
		name string
		l    scmfetch.Limits
	}{
		{"skill", scmfetch.SkillLimits()},
		{"import_hosted", scmfetch.ImportHostedLimits()},
		{"import_local", scmfetch.ImportLocalLimits()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.l.MaxFiles <= 0 || tc.l.MaxFileBytes <= 0 || tc.l.MaxTotal <= 0 || tc.l.MaxDownload <= 0 || tc.l.MaxUnpacked <= 0 {
				t.Errorf("preset %s has non-positive limit: %+v", tc.name, tc.l)
			}
		})
	}
	if got := (scmfetch.Limits{}).WithDefaults().MaxNameBytes; got != scmfetch.DefaultMaxNameBytes {
		t.Errorf("WithDefaults().MaxNameBytes = %d, want %d", got, scmfetch.DefaultMaxNameBytes)
	}
}

func TestCacheKeysIncludeProviderAndHost(t *testing.T) {
	gl := scm.Repo{Provider: scm.GitLab, Host: "gitlab.com", Path: scm.RepoPath{"Grp", "Sub", "Proj"}}
	gh := scm.Repo{Provider: scm.GitHub, Host: "github.com", Path: scm.RepoPath{"Grp", "Proj"}}

	if got, want := scmfetch.RefCacheKey(gl, "Main", "gitlab:secret:abc"), "ref:gitlab:gitlab.com/grp/sub/proj@Main#gitlab:secret:abc"; got != want {
		t.Errorf("RefCacheKey(gl) = %q, want %q", got, want)
	}
	if got, want := scmfetch.RefCacheKey(gh, "main", ""), "ref:github:github.com/grp/proj@main#anon"; got != want {
		t.Errorf("RefCacheKey(gh) = %q, want %q", got, want)
	}
	if got, want := scmfetch.TreeCacheKey(gl, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "/dir/sub/", ""), "tree:gitlab:gitlab.com/grp/sub/proj@aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa:dir/sub#anon"; got != want {
		t.Errorf("TreeCacheKey(gl) = %q, want %q", got, want)
	}
	refP, treeP := scmfetch.RepoCacheKeyPrefixes(gl)
	if refP != "ref:gitlab:gitlab.com/grp/sub/proj@" || treeP != "tree:gitlab:gitlab.com/grp/sub/proj@" {
		t.Errorf("RepoCacheKeyPrefixes = (%q, %q)", refP, treeP)
	}
}

func TestClassifyRemoteFetchErrorAndHook(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	cred := scmfetch.Credential{Token: "fake-secret-token", Kind: scmfetch.CredSecret}

	// Custom provider hook is invoked for ReasonStatus (e.g. ADO 203 HTML sign-in -> auth_rejected).
	adoHook := func(status int, header http.Header, body []byte, repo string, c scmfetch.Credential, n time.Time) *scmfetch.Error {
		if status == http.StatusNonAuthoritativeInfo {
			return &scmfetch.Error{Kind: scmfetch.KindAuthRejected, Provider: scm.AzureDevOps, Status: status, Repo: repo, CredKind: c.Kind}
		}
		return scmfetch.DefaultClassifyStatus(scm.AzureDevOps, status, header, body, repo, c, n)
	}

	fe := &remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusNonAuthoritativeInfo}
	got := scmfetch.ClassifyRemoteFetchError(fe, scm.AzureDevOps, "org/proj/repo", cred, now, adoHook)
	if got.Kind != scmfetch.KindAuthRejected || got.Provider != scm.AzureDevOps {
		t.Fatalf("got %+v, want KindAuthRejected / AzureDevOps", got)
	}
	if !strings.Contains(got.Error(), "Azure DevOps") {
		t.Errorf("Error() = %q, want provider display name", got.Error())
	}
	if strings.Contains(got.Error(), "fake-secret-token") {
		t.Errorf("Error() leaked token: %q", got.Error())
	}

	// Nil hook falls back to DefaultClassifyStatus and RateLimit-Reset header.
	h := http.Header{}
	h.Set("RateLimit-Reset", fmt.Sprintf("%d", now.Add(45*time.Second).Unix()))
	fe429 := &remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusTooManyRequests, Header: h}
	got429 := scmfetch.ClassifyRemoteFetchError(fe429, scm.GitLab, "grp/proj", cred, now, nil)
	if got429.Kind != scmfetch.KindRateLimited || got429.RetryAfter != 45*time.Second {
		t.Fatalf("429 got %+v, want KindRateLimited / 45s", got429)
	}
}

func TestGuardedHTTPDoer_Hop0AuthAndRedirects(t *testing.T) {
	const fakeToken = "Bearer fake-token-never-on-redirect"
	var seenAuth []string

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = append(seenAuth, r.URL.Path+":"+r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/hop0":
			http.Redirect(w, r, srv.URL+"/hop1", http.StatusFound)
		case "/hop1":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		case "/to-evil":
			http.Redirect(w, r, "https://evil.example/steal", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, srv.URL+"/loop", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	host := u.Hostname()

	// 1. Authorization sent ONLY on hop 0, NEVER on redirect (even same-host).
	doer := scmfetch.NewGuardedHTTPDoer(srv.Client().Transport, []string{host}, 3)
	resp, err := doer.Open(context.Background(), scmfetch.Request{
		URL:           srv.URL + "/hop0",
		Authorization: fakeToken,
	})
	if err != nil {
		t.Fatalf("Open(/hop0) unexpected err: %v", err)
	}
	_ = resp.Body.Close()
	if len(seenAuth) != 2 || seenAuth[0] != "/hop0:"+fakeToken || seenAuth[1] != "/hop1:" {
		t.Fatalf("seenAuth = %v, want [/hop0:%s /hop1:]", seenAuth, fakeToken)
	}

	// 2. Redirect to non-allowlisted host fails with ReasonHostNotAllowed.
	_, err = doer.Open(context.Background(), scmfetch.Request{
		URL:           srv.URL + "/to-evil",
		Authorization: fakeToken,
	})
	var fe *remotefetch.Error
	if !errors.As(err, &fe) || fe.Reason != remotefetch.ReasonHostNotAllowed {
		t.Fatalf("Open(/to-evil) err = %v, want ReasonHostNotAllowed", err)
	}

	// 3. Empty AllowedHosts refuses Authorization.
	emptyDoer := scmfetch.NewGuardedHTTPDoer(srv.Client().Transport, nil, 3)
	_, err = emptyDoer.Open(context.Background(), scmfetch.Request{
		URL:           srv.URL + "/hop1",
		Authorization: fakeToken,
	})
	if !errors.As(err, &fe) || fe.Reason != remotefetch.ReasonAuthorization {
		t.Fatalf("empty AllowedHosts with auth err = %v, want ReasonAuthorization", err)
	}

	// 4. Redirect cap enforced.
	_, err = doer.Open(context.Background(), scmfetch.Request{URL: srv.URL + "/loop"})
	if !errors.As(err, &fe) || fe.Reason != remotefetch.ReasonRedirects {
		t.Fatalf("Open(/loop) err = %v, want ReasonRedirects", err)
	}

	// 5. RequireHTTPS rejects http://.
	doer.RequireHTTPS = true
	_, err = doer.Open(context.Background(), scmfetch.Request{URL: srv.URL + "/hop1"})
	if !errors.As(err, &fe) || fe.Reason != remotefetch.ReasonScheme {
		t.Fatalf("RequireHTTPS err = %v, want ReasonScheme", err)
	}
}

type stubFetcher struct {
	provider scm.Provider
	hosts    []string
}

func (s *stubFetcher) Provider() scm.Provider { return s.provider }
func (s *stubFetcher) ParseWebURL(raw string) (scmfetch.Source, error) {
	return scmfetch.Source{
		Repo: scm.Repo{Provider: s.provider, Host: "gitlab.com", Path: scm.RepoPath{"grp", "proj"}},
		Ref:  "main",
	}, nil
}
func (s *stubFetcher) ResolveRef(context.Context, scmfetch.Source, scmfetch.Credential) (scmfetch.ResolvedRef, scmfetch.Source, error) {
	return scmfetch.ResolvedRef{}, scmfetch.Source{}, nil
}
func (s *stubFetcher) ListTree(context.Context, scmfetch.Source, string, scmfetch.Credential, scmfetch.Limits) (scmfetch.Tree, error) {
	return scmfetch.Tree{}, nil
}
func (s *stubFetcher) FetchFile(context.Context, scmfetch.Source, string, scmfetch.File, scmfetch.Credential, io.Writer) error {
	return nil
}
func (s *stubFetcher) FetchFolder(context.Context, scmfetch.Source, scmfetch.Credential, *os.Root, scmfetch.Limits) (scmfetch.FolderResult, error) {
	return scmfetch.FolderResult{}, nil
}
func (s *stubFetcher) AllowedHosts() []string { return s.hosts }

func TestRegistryForURL(t *testing.T) {
	reg := scmfetch.NewRegistry(nil)
	glFetcher := &stubFetcher{provider: scm.GitLab, hosts: []string{"gitlab.com"}}
	reg.Register(glFetcher)

	// Registered provider dispatches cleanly.
	f, src, err := reg.ForURL("https://gitlab.com/grp/proj/-/tree/main")
	if err != nil {
		t.Fatalf("ForURL(gitlab) err = %v", err)
	}
	if f != glFetcher || src.Repo.Provider != scm.GitLab {
		t.Errorf("got (%v, %+v), want glFetcher / GitLab", f, src)
	}

	// Known provider but unregistered -> ErrProviderNotRegistered.
	_, _, err = reg.ForURL("https://github.com/acme/repo")
	var se *scmfetch.Error
	if !errors.As(err, &se) || se.Kind != scmfetch.KindInvalidSource || !errors.Is(err, scmfetch.ErrProviderNotRegistered) {
		t.Fatalf("ForURL(unregistered github) err = %v, want KindInvalidSource wrapping ErrProviderNotRegistered", err)
	}

	// Unknown host -> ErrUnknownHost.
	_, _, err = reg.ForURL("https://unknown.example/org/repo")
	if !errors.As(err, &se) || se.Kind != scmfetch.KindInvalidSource || !errors.Is(err, scmfetch.ErrUnknownHost) {
		t.Fatalf("ForURL(unknown host) err = %v, want KindInvalidSource wrapping ErrUnknownHost", err)
	}

	// Userinfo rejected without echoing credentials.
	_, _, err = reg.ForURL("https://user:SUPER_SECRET@gitlab.com/grp/proj")
	if !errors.As(err, &se) || se.Kind != scmfetch.KindInvalidSource {
		t.Fatalf("ForURL(userinfo) err = %v, want KindInvalidSource", err)
	}
	if strings.Contains(err.Error(), "SUPER_SECRET") {
		t.Errorf("ForURL error leaked secret: %v", err)
	}

	// Non-HTTPS and non-443 rejected.
	for _, bad := range []string{
		"http://gitlab.com/grp/proj",
		"https://gitlab.com:8443/grp/proj",
		"https://api.github.com/repos/a/b",
	} {
		if _, _, err := reg.ForURL(bad); err == nil {
			t.Errorf("ForURL(%q) expected error, got nil", bad)
		}
	}
}

func TestExtractTarGz_UnknownFileSizeTreeVerification(t *testing.T) {
	// Providers like GitLab omit file sizes in ListTree (File.Size == -1)
	// while providing BlobSHA. Verify ExtractTarGz verifies blob SHA cleanly.
	content := []byte("hello gitlab\n")
	h := sha1.New() //nolint:gosec // git blob object IDs are SHA-1
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(content))
	_, _ = h.Write(content)
	blobSHA := hex.EncodeToString(h.Sum(nil))
	commitSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	if err := tw.WriteHeader(&tar.Header{
		Typeflag:   tar.TypeXGlobalHeader,
		Name:       "pax_global_header",
		PAXRecords: map[string]string{"comment": commitSHA},
	}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     "proj-" + commitSHA + "/sub/file.txt",
		Mode:     0o644,
		Size:     int64(len(content)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	tree := &scmfetch.Tree{
		Files: []scmfetch.File{
			{Path: "file.txt", Mode: 0o644, Size: -1, BlobSHA: blobSHA},
		},
	}
	res, err := scmfetch.ExtractTarGz(&buf, root, scmfetch.TarExtractOptions{
		Provider:    scm.GitLab,
		Repo:        "grp/proj",
		SubPath:     "sub",
		ExpectedSHA: commitSHA,
		Tree:        tree,
		Limits:      scmfetch.ImportHostedLimits(),
	})
	if err != nil {
		t.Fatalf("ExtractTarGz err = %v", err)
	}
	if res.Files != 1 || res.Bytes != int64(len(content)) {
		t.Errorf("ExtractResult = %+v, want 1 file / %d bytes", res, len(content))
	}
}

func TestExtractTarGz_TopDirContainsAndSizeCheck(t *testing.T) {
	makeTar := func(topDir string, files map[string][]byte) []byte {
		var buf bytes.Buffer
		gzw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gzw)
		_ = tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeDir,
			Name:     topDir + "/",
			Mode:     0o755,
		})
		for name, body := range files {
			_ = tw.WriteHeader(&tar.Header{
				Typeflag: tar.TypeReg,
				Name:     topDir + "/" + name,
				Mode:     0o644,
				Size:     int64(len(body)),
			})
			_, _ = tw.Write(body)
		}
		_ = tw.Close()
		_ = gzw.Close()
		return buf.Bytes()
	}

	const shaPrefix = "53b64fde053d"
	content := []byte("hello bitbucket\n")

	t.Run("matching top-dir and matching size succeeds", func(t *testing.T) {
		raw := makeTar("ws-repo-"+shaPrefix, map[string][]byte{"sub/file.txt": content})
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()

		tree := &scmfetch.Tree{
			Files: []scmfetch.File{{Path: "file.txt", Mode: 0o644, Size: int64(len(content))}},
		}
		res, err := scmfetch.ExtractTarGz(bytes.NewReader(raw), root, scmfetch.TarExtractOptions{
			Provider:              scm.Bitbucket,
			Repo:                  "ws/repo",
			SubPath:               "sub",
			RequireTopDirContains: shaPrefix,
			Tree:                  tree,
			Limits:                scmfetch.ImportHostedLimits(),
		})
		if err != nil {
			t.Fatalf("ExtractTarGz err = %v", err)
		}
		if res.Files != 1 || res.Bytes != int64(len(content)) {
			t.Errorf("ExtractResult = %+v, want 1 file / %d bytes", res, len(content))
		}
	})

	t.Run("mismatched top-dir fails with KindUpstream", func(t *testing.T) {
		raw := makeTar("ws-repo-deadbeef0000", map[string][]byte{"sub/file.txt": content})
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()

		_, err = scmfetch.ExtractTarGz(bytes.NewReader(raw), root, scmfetch.TarExtractOptions{
			Provider:              scm.Bitbucket,
			Repo:                  "ws/repo",
			SubPath:               "sub",
			RequireTopDirContains: shaPrefix,
			Limits:                scmfetch.ImportHostedLimits(),
		})
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUpstream {
			t.Fatalf("err = %v, want KindUpstream", err)
		}
	})

	t.Run("mismatched file size against tree fails with KindUpstream", func(t *testing.T) {
		raw := makeTar("ws-repo-"+shaPrefix, map[string][]byte{"sub/file.txt": content})
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()

		tree := &scmfetch.Tree{
			Files: []scmfetch.File{{Path: "file.txt", Mode: 0o644, Size: int64(len(content)) + 5}},
		}
		_, err = scmfetch.ExtractTarGz(bytes.NewReader(raw), root, scmfetch.TarExtractOptions{
			Provider:              scm.Bitbucket,
			Repo:                  "ws/repo",
			SubPath:               "sub",
			RequireTopDirContains: shaPrefix,
			Tree:                  tree,
			Limits:                scmfetch.ImportHostedLimits(),
		})
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUpstream {
			t.Fatalf("err = %v, want KindUpstream", err)
		}
	})

	t.Run("multiple top-level directories fail with KindUpstream", func(t *testing.T) {
		var buf bytes.Buffer
		gzw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gzw)
		_ = tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     "ws-repo-" + shaPrefix + "/sub/a.txt",
			Mode:     0o644,
			Size:     int64(len(content)),
		})
		_, _ = tw.Write(content)
		_ = tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     "ws-repo-" + shaPrefix + "-second/sub/b.txt",
			Mode:     0o644,
			Size:     int64(len(content)),
		})
		_, _ = tw.Write(content)
		_ = tw.Close()
		_ = gzw.Close()

		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()

		_, err = scmfetch.ExtractTarGz(bytes.NewReader(buf.Bytes()), root, scmfetch.TarExtractOptions{
			Provider:              scm.Bitbucket,
			Repo:                  "ws/repo",
			SubPath:               "sub",
			RequireTopDirContains: shaPrefix,
			Limits:                scmfetch.ImportHostedLimits(),
		})
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUpstream {
			t.Fatalf("err = %v, want KindUpstream", err)
		}
	})
}

func TestShouldUseRawAndWriteRawFiles(t *testing.T) {
	t.Run("ShouldUseRaw thresholds and overflow guard", func(t *testing.T) {
		tree := &scmfetch.Tree{
			Files: []scmfetch.File{
				{Path: "a.txt", Size: 10},
				{Path: "b.txt", Size: 20},
			},
		}
		if !scmfetch.ShouldUseRaw(tree, scmfetch.Limits{}, 0, 0) {
			t.Errorf("expected small tree to use raw")
		}
		if scmfetch.ShouldUseRaw(tree, scmfetch.Limits{RawMaxFiles: 1}, 0, 0) {
			t.Errorf("expected >RawMaxFiles to return false")
		}
		if scmfetch.ShouldUseRaw(tree, scmfetch.Limits{RawMaxBytes: 25}, 0, 0) {
			t.Errorf("expected >RawMaxBytes to return false")
		}
		if scmfetch.ShouldUseRaw(tree, scmfetch.Limits{RawMaxFiles: -1}, 0, 0) {
			t.Errorf("expected negative RawMaxFiles to disable raw")
		}
		if scmfetch.ShouldUseRaw(&scmfetch.Tree{Files: []scmfetch.File{{Path: "a.txt", Size: -1}}}, scmfetch.Limits{}, 0, 0) {
			t.Errorf("expected unknown size (-1) to return false")
		}
	})

	t.Run("WriteRawFiles writes files and cleans up on error or collision", func(t *testing.T) {
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()
		if err := root.WriteFile("keep.txt", []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Duplicate path collision leaves dst clean (except pre-existing keep.txt).
		dupTree := &scmfetch.Tree{
			Files: []scmfetch.File{
				{Path: "sub/a.txt", Mode: 0o644, Size: 3},
				{Path: "sub/a.txt", Mode: 0o644, Size: 3},
			},
		}
		_, err = scmfetch.WriteRawFiles(context.Background(), dupTree, root, scmfetch.RawWriteOptions{
			Provider: scm.Bitbucket,
			Repo:     "ws/repo",
			Limits:   scmfetch.ImportHostedLimits(),
			Fetch: func(ctx context.Context, f scmfetch.File, w io.Writer) error {
				_, err := w.Write([]byte("abc"))
				return err
			},
		})
		var se *scmfetch.Error
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUnsupportedContent {
			t.Fatalf("dup path err = %v, want KindUnsupportedContent", err)
		}
		if _, err := root.Stat("sub"); !os.IsNotExist(err) {
			t.Errorf("sub dir should have been cleaned up on error")
		}
		if _, err := root.Stat("keep.txt"); err != nil {
			t.Errorf("pre-existing keep.txt must be preserved: %v", err)
		}

		// Fetch error cleans up newly written files.
		errTree := &scmfetch.Tree{
			Files: []scmfetch.File{
				{Path: "dir/ok.txt", Mode: 0o644, Size: 2},
				{Path: "dir/bad.txt", Mode: 0o644, Size: 2},
			},
		}
		_, err = scmfetch.WriteRawFiles(context.Background(), errTree, root, scmfetch.RawWriteOptions{
			Provider:    scm.Bitbucket,
			Repo:        "ws/repo",
			Limits:      scmfetch.ImportHostedLimits(),
			Concurrency: 1,
			Fetch: func(ctx context.Context, f scmfetch.File, w io.Writer) error {
				if f.Path == "dir/bad.txt" {
					return &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Hint: "size mismatch"}
				}
				_, err := w.Write([]byte("ok"))
				return err
			},
		})
		if !errors.As(err, &se) || se.Kind != scmfetch.KindUpstream {
			t.Fatalf("fetch err = %v, want KindUpstream", err)
		}
		if _, err := root.Stat("dir"); !os.IsNotExist(err) {
			t.Errorf("dir should have been cleaned up on fetch error")
		}
	})
}

func TestNewNoRedirectDoerAndGuardedDisableRedirects(t *testing.T) {
	d := scmfetch.NewNoRedirectDoer([]string{"dev.azure.com"}, remotefetch.NetworkVetted, 1<<20, 5*time.Second, nil)
	rfd, ok := d.(*scmfetch.RemoteFetchDoer)
	if !ok || rfd.Fetcher == nil {
		t.Fatalf("expected *scmfetch.RemoteFetchDoer with non-nil Fetcher, got %T", d)
	}
	if !rfd.Fetcher.RedirectsDisabled() {
		t.Fatalf("NewNoRedirectDoer must set RedirectsDisabled() = true")
	}

	targetHit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/final", http.StatusFound)
	}))
	defer origin.Close()

	ou, _ := url.Parse(origin.URL)
	tu, _ := url.Parse(target.URL)
	gd := scmfetch.NewGuardedHTTPDoer(origin.Client().Transport, []string{ou.Hostname(), tu.Hostname()}, 3)
	gd.DisableRedirects = true

	_, err := gd.Open(context.Background(), scmfetch.Request{URL: origin.URL + "/start"})
	var rfe *remotefetch.Error
	if !errors.As(err, &rfe) || rfe.Reason != remotefetch.ReasonRedirects {
		t.Fatalf("err = %v, want *remotefetch.Error with ReasonRedirects", err)
	}
	if targetHit {
		t.Fatal("redirect target must not be contacted when DisableRedirects is true")
	}
}

func TestExtractTarGz_DriveLetterRejected(t *testing.T) {
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	body := []byte("evil")
	if err := tw.WriteHeader(&tar.Header{
		Name:     "C:evil.txt",
		Typeflag: tar.TypeReg,
		Size:     int64(len(body)),
		Mode:     0o644,
	}); err != nil {
		t.Fatalf("WriteHeader: %v", err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatalf("Write: %v", err)
	}
	_ = tw.Close()
	_ = gzw.Close()

	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	_, err = scmfetch.ExtractTarGz(&buf, root, scmfetch.TarExtractOptions{
		Provider: scm.GitLab,
		Repo:     "grp/proj",
		Limits:   scmfetch.ImportHostedLimits(),
	})
	var se *scmfetch.Error
	if !errors.As(err, &se) || se.Kind != scmfetch.KindUnsupportedContent {
		t.Fatalf("err = %v, want KindUnsupportedContent", err)
	}
}
