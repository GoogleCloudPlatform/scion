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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

func TestGitHubFetcherAdapter_ThroughRegistryAndInterface(t *testing.T) {
	const (
		shaSlashed = "2222222222222222222222222222222222222222"
		treeSHA    = "3333333333333333333333333333333333333333"
		fakeToken  = "fake-gh-adapter-token"
	)

	fileBytes := []byte("name: demo\n")
	fileBlobSHA := gitBlobSHA(fileBytes)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/templates/git/matching-refs/heads/feat":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"ref": "refs/heads/feat/v2",
					"object": map[string]any{
						"type": "commit",
						"sha":  shaSlashed,
					},
				},
			})
		case "/repos/acme/templates/git/trees/" + shaSlashed + ":tmpl/app":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha":       treeSHA,
				"truncated": false,
				"tree": []map[string]any{
					{
						"path": "config.yaml",
						"mode": "100644",
						"type": "blob",
						"sha":  fileBlobSHA,
						"size": len(fileBytes),
					},
				},
			})
		case "/acme/templates/" + shaSlashed + "/tmpl/app/config.yaml":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(fileBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ep := Endpoint{
		APIBase:  srv.URL,
		RawBase:  srv.URL,
		WebHost:  "github.com",
		Codeload: u.Hostname(),
	}
	client := New(Options{
		Endpoint: ep,
		Doer:     scmfetch.NewGuardedHTTPDoer(srv.Client().Transport, []string{u.Hostname()}, 3),
		Cooldown: NewCooldown(nil),
	})

	var fetcher scmfetch.Fetcher = NewFetcher(client)
	if fetcher.Provider() != scm.GitHub {
		t.Fatalf("Provider() = %q, want github", fetcher.Provider())
	}
	if !slices.Contains(fetcher.AllowedHosts(), "github.com") {
		t.Errorf("AllowedHosts() = %v, missing github.com", fetcher.AllowedHosts())
	}

	reg := scmfetch.NewRegistry(nil)
	reg.Register(fetcher)

	// Dispatch via Registry.ForURL with an ambiguous slashed-branch URL.
	gotFetcher, src, err := reg.ForURL("https://github.com/acme/templates/tree/feat/v2/tmpl/app")
	if err != nil {
		t.Fatalf("Registry.ForURL err = %v", err)
	}
	if gotFetcher.Provider() != scm.GitHub {
		t.Fatalf("dispatched provider = %q, want github", gotFetcher.Provider())
	}
	if src.Repo.Canonical() != "github.com/acme/templates" {
		t.Errorf("src.Repo.Canonical() = %q, want github.com/acme/templates", src.Repo.Canonical())
	}
	if len(src.RefAmbiguous) != 4 {
		t.Fatalf("RefAmbiguous = %v, want 4 segments", src.RefAmbiguous)
	}

	cred := scmfetch.Credential{Token: fakeToken, Kind: scmfetch.CredSecret, Scope: "github:secret:test"}

	// 1. ResolveRef disambiguates slashed branch via matching-refs.
	resolved, resolvedSrc, err := gotFetcher.ResolveRef(context.Background(), src, cred)
	if err != nil {
		t.Fatalf("ResolveRef err = %v", err)
	}
	if resolved.CommitSHA != shaSlashed || resolved.Ref != "feat/v2" || resolved.Kind != scmfetch.RefBranch {
		t.Fatalf("ResolveRef = %+v, want sha=%s ref=feat/v2 kind=branch", resolved, shaSlashed)
	}
	if resolvedSrc.Ref != "feat/v2" || resolvedSrc.Path != "tmpl/app" || len(resolvedSrc.RefAmbiguous) != 0 {
		t.Fatalf("resolvedSrc = %+v, want ref=feat/v2 path=tmpl/app RefAmbiguous=nil", resolvedSrc)
	}

	// 2. ListTree returns files with sizes and blob SHAs.
	tree, err := gotFetcher.ListTree(context.Background(), resolvedSrc, resolved.CommitSHA, cred, scmfetch.ImportHostedLimits())
	if err != nil {
		t.Fatalf("ListTree err = %v", err)
	}
	if tree.TreeSHA != treeSHA || len(tree.Files) != 1 || tree.Files[0].Path != "config.yaml" {
		t.Fatalf("ListTree = %+v, want treeSHA=%s and 1 file", tree, treeSHA)
	}

	// 3. FetchFile streams the file with blob verification.
	var fileBuf bytes.Buffer
	if err := gotFetcher.FetchFile(context.Background(), resolvedSrc, resolved.CommitSHA, tree.Files[0], cred, &fileBuf); err != nil {
		t.Fatalf("FetchFile err = %v", err)
	}
	if !bytes.Equal(fileBuf.Bytes(), fileBytes) {
		t.Errorf("FetchFile content = %q, want %q", fileBuf.Bytes(), fileBytes)
	}

	// 4. FetchFolder materializes into *os.Root.
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	res, err := gotFetcher.FetchFolder(context.Background(), src, cred, root, scmfetch.ImportHostedLimits())
	if err != nil {
		t.Fatalf("FetchFolder err = %v", err)
	}
	if res.CommitSHA != shaSlashed || res.TreeSHA != treeSHA || res.Files != 1 || res.Bytes != int64(len(fileBytes)) {
		t.Fatalf("FetchFolder = %+v, unexpected", res)
	}
	gotOnDisk, err := root.ReadFile("config.yaml")
	if err != nil {
		t.Fatalf("root.ReadFile err = %v", err)
	}
	if !bytes.Equal(gotOnDisk, fileBytes) {
		t.Errorf("disk content = %q, want %q", gotOnDisk, fileBytes)
	}

	// 5. Rejects non-GitHub Source cleanly.
	badSrc := scmfetch.Source{
		Repo: scm.Repo{Provider: scm.GitLab, Host: "gitlab.com", Path: scm.RepoPath{"grp", "proj"}},
	}
	_, _, err = gotFetcher.ResolveRef(context.Background(), badSrc, cred)
	var se *scmfetch.Error
	if !errors.As(err, &se) || se.Kind != scmfetch.KindInvalidSource {
		t.Fatalf("non-GitHub source err = %v, want KindInvalidSource", err)
	}
}
