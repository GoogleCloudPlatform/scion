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
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/adofetch/adofake"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

// TestADOURLContract pins the end-to-end contract across ParseWebURL ->
// ResolveRef -> ListTree -> FetchFolder for every accepted (and key rejected)
// Azure DevOps web URL form against adofake, including a repo where a branch
// and a tag share the exact same name.
func TestADOURLContract(t *testing.T) {
	const (
		shaMain      = "1111111111111111111111111111111111111111"
		shaBranchV1  = "2222222222222222222222222222222222222222"
		shaTagV1     = "3333333333333333333333333333333333333333"
		shaSlashBr   = "4444444444444444444444444444444444444444"
		shaSlashTag  = "5555555555555555555555555555555555555555"
		shaTagObj    = "6666666666666666666666666666666666666666"
		shaOnlyTag   = "7777777777777777777777777777777777777777"
		shaOnlyBr    = "8888888888888888888888888888888888888888"
		shaDirectSHA = "9999999999999999999999999999999999999999"
	)

	fake := adofake.New()
	defer fake.Close()

	addFiles := func(repo *adofake.Repo, sha, marker string) {
		repo.AddCommit(sha, map[string][]byte{
			"root.txt":              []byte("root-" + marker),
			"sub/nested/hello.txt":  []byte("nested-" + marker),
			"my dir/with space.txt": []byte("space-" + marker),
		})
	}

	// Primary repo: acme/proj/repo — includes branch & tag with the SAME name
	// ("v1" lightweight and "rel/v2" annotated) at distinct commits.
	repo := adofake.NewRepo("acme", "proj", "repo")
	repo.DefaultBranch = "main"
	repo.Branches["main"] = shaMain
	repo.Branches["v1"] = shaBranchV1
	repo.Tags["v1"] = shaTagV1
	repo.Branches["rel/v2"] = shaSlashBr
	repo.AnnotatedTags["rel/v2"] = [2]string{shaTagObj, shaSlashTag}
	repo.Tags["onlytag"] = shaOnlyTag
	repo.Branches["onlybranch"] = shaOnlyBr
	for sha, m := range map[string]string{
		shaMain:      "main",
		shaBranchV1:  "branch-v1",
		shaTagV1:     "tag-v1",
		shaSlashBr:   "slash-br",
		shaSlashTag:  "slash-tag",
		shaOnlyTag:   "onlytag",
		shaOnlyBr:    "onlybranch",
		shaDirectSHA: "direct-sha",
	} {
		addFiles(repo, sha, m)
	}
	fake.AddRepo(repo)

	// Default-project repo where project == repo: acme/solo/solo.
	solo := adofake.NewRepo("acme", "solo", "solo")
	solo.DefaultBranch = "main"
	solo.Branches["main"] = shaMain
	addFiles(solo, shaMain, "solo")
	fake.AddRepo(solo)

	client := newTestClient(fake)
	ctx := context.Background()

	type row struct {
		name           string
		rawURL         string
		wantParseErr   scmfetch.Kind
		wantRepoPath   scm.RepoPath
		wantSourceRef  string
		wantSourcePath string
		wantResolveErr scmfetch.Kind
		wantCommitSHA  string
		wantRefKind    scmfetch.RefKind
		wantResolved   string // ResolvedRef.Ref (short ref name)
		wantFile       string // relative file expected after FetchFolder
		wantContent    string
	}

	rows := []row{
		{
			name:          "dev.azure.com bare repo defaults to default branch at root",
			rawURL:        "https://dev.azure.com/acme/proj/_git/repo",
			wantRepoPath:  scm.RepoPath{"acme", "proj", "repo"},
			wantSourceRef: "",
			wantCommitSHA: shaMain,
			wantRefKind:   scmfetch.RefDefault,
			wantResolved:  "main",
			wantFile:      "root.txt",
			wantContent:   "root-main",
		},
		{
			name:          "dev.azure.com default project equals repo",
			rawURL:        "https://dev.azure.com/acme/_git/solo",
			wantRepoPath:  scm.RepoPath{"acme", "solo", "solo"},
			wantSourceRef: "",
			wantCommitSHA: shaMain,
			wantRefKind:   scmfetch.RefDefault,
			wantResolved:  "main",
			wantFile:      "root.txt",
			wantContent:   "root-solo",
		},
		{
			name:           "dev.azure.com path=/ resolves repo root",
			rawURL:         "https://dev.azure.com/acme/proj/_git/repo?path=/&version=GBmain",
			wantRepoPath:   scm.RepoPath{"acme", "proj", "repo"},
			wantSourceRef:  "refs/heads/main",
			wantSourcePath: "",
			wantCommitSHA:  shaMain,
			wantRefKind:    scmfetch.RefBranch,
			wantResolved:   "main",
			wantFile:       "root.txt",
			wantContent:    "root-main",
		},
		{
			name:           "dev.azure.com nested path with trailing slash",
			rawURL:         "https://dev.azure.com/acme/proj/_git/repo?path=/sub/nested/&version=GBmain",
			wantRepoPath:   scm.RepoPath{"acme", "proj", "repo"},
			wantSourceRef:  "refs/heads/main",
			wantSourcePath: "sub/nested",
			wantCommitSHA:  shaMain,
			wantRefKind:    scmfetch.RefBranch,
			wantResolved:   "main",
			wantFile:       "hello.txt",
			wantContent:    "nested-main",
		},
		{
			name:           "dev.azure.com percent-encoded path with space",
			rawURL:         "https://dev.azure.com/acme/proj/_git/repo?path=%2Fmy%20dir&version=GBmain",
			wantRepoPath:   scm.RepoPath{"acme", "proj", "repo"},
			wantSourceRef:  "refs/heads/main",
			wantSourcePath: "my dir",
			wantCommitSHA:  shaMain,
			wantRefKind:    scmfetch.RefBranch,
			wantResolved:   "main",
			wantFile:       "with space.txt",
			wantContent:    "space-main",
		},
		{
			name:           "same-name collision: GBv1 resolves branch commit",
			rawURL:         "https://dev.azure.com/acme/proj/_git/repo?version=GBv1&path=/sub/nested",
			wantRepoPath:   scm.RepoPath{"acme", "proj", "repo"},
			wantSourceRef:  "refs/heads/v1",
			wantSourcePath: "sub/nested",
			wantCommitSHA:  shaBranchV1,
			wantRefKind:    scmfetch.RefBranch,
			wantResolved:   "v1",
			wantFile:       "hello.txt",
			wantContent:    "nested-branch-v1",
		},
		{
			name:           "same-name collision: GTv1 resolves lightweight tag commit (not branch)",
			rawURL:         "https://dev.azure.com/acme/proj/_git/repo?version=GTv1&path=/sub/nested",
			wantRepoPath:   scm.RepoPath{"acme", "proj", "repo"},
			wantSourceRef:  "refs/tags/v1",
			wantSourcePath: "sub/nested",
			wantCommitSHA:  shaTagV1,
			wantRefKind:    scmfetch.RefTag,
			wantResolved:   "v1",
			wantFile:       "hello.txt",
			wantContent:    "nested-tag-v1",
		},
		{
			name:           "same-name slashed collision: GBrel/v2 resolves slashed branch",
			rawURL:         "https://dev.azure.com/acme/proj/_git/repo?version=GBrel/v2&path=/sub/nested",
			wantRepoPath:   scm.RepoPath{"acme", "proj", "repo"},
			wantSourceRef:  "refs/heads/rel/v2",
			wantSourcePath: "sub/nested",
			wantCommitSHA:  shaSlashBr,
			wantRefKind:    scmfetch.RefBranch,
			wantResolved:   "rel/v2",
			wantFile:       "hello.txt",
			wantContent:    "nested-slash-br",
		},
		{
			name:           "same-name slashed collision: GTrel/v2 resolves peeled annotated tag",
			rawURL:         "https://dev.azure.com/acme/proj/_git/repo?version=GTrel%2Fv2&path=/sub/nested",
			wantRepoPath:   scm.RepoPath{"acme", "proj", "repo"},
			wantSourceRef:  "refs/tags/rel/v2",
			wantSourcePath: "sub/nested",
			wantCommitSHA:  shaSlashTag,
			wantRefKind:    scmfetch.RefTag,
			wantResolved:   "rel/v2",
			wantFile:       "hello.txt",
			wantContent:    "nested-slash-tag",
		},
		{
			name:           "GBonlytag does not fall back to tag (not_found)",
			rawURL:         "https://dev.azure.com/acme/proj/_git/repo?version=GBonlytag",
			wantRepoPath:   scm.RepoPath{"acme", "proj", "repo"},
			wantSourceRef:  "refs/heads/onlytag",
			wantResolveErr: scmfetch.KindNotFound,
		},
		{
			name:           "GTonlybranch does not fall back to branch (not_found)",
			rawURL:         "https://dev.azure.com/acme/proj/_git/repo?version=GTonlybranch",
			wantRepoPath:   scm.RepoPath{"acme", "proj", "repo"},
			wantSourceRef:  "refs/tags/onlybranch",
			wantResolveErr: scmfetch.KindNotFound,
		},
		{
			name:           "GC uppercase commit SHA resolves exact commit",
			rawURL:         "https://dev.azure.com/acme/proj/_git/repo?version=GC" + strings.ToUpper(shaDirectSHA) + "&path=/sub/nested",
			wantRepoPath:   scm.RepoPath{"acme", "proj", "repo"},
			wantSourceRef:  shaDirectSHA,
			wantSourcePath: "sub/nested",
			wantCommitSHA:  shaDirectSHA,
			wantRefKind:    scmfetch.RefSHA,
			wantResolved:   shaDirectSHA,
			wantFile:       "hello.txt",
			wantContent:    "nested-direct-sha",
		},
		{
			name:           "legacy visualstudio.com with project, nested path, and GT tag",
			rawURL:         "https://acme.visualstudio.com/proj/_git/repo?path=/sub/nested&version=GTv1",
			wantRepoPath:   scm.RepoPath{"acme", "proj", "repo"},
			wantSourceRef:  "refs/tags/v1",
			wantSourcePath: "sub/nested",
			wantCommitSHA:  shaTagV1,
			wantRefKind:    scmfetch.RefTag,
			wantResolved:   "v1",
			wantFile:       "hello.txt",
			wantContent:    "nested-tag-v1",
		},
		{
			name:          "legacy visualstudio.com DefaultCollection with slashed branch",
			rawURL:        "https://acme.visualstudio.com/DefaultCollection/proj/_git/repo?version=GBrel/v2",
			wantRepoPath:  scm.RepoPath{"acme", "proj", "repo"},
			wantSourceRef: "refs/heads/rel/v2",
			wantCommitSHA: shaSlashBr,
			wantRefKind:   scmfetch.RefBranch,
			wantResolved:  "rel/v2",
			wantFile:      "root.txt",
			wantContent:   "root-slash-br",
		},
		{
			name:          "legacy visualstudio.com default project equals repo",
			rawURL:        "https://acme.visualstudio.com/_git/solo",
			wantRepoPath:  scm.RepoPath{"acme", "solo", "solo"},
			wantSourceRef: "",
			wantCommitSHA: shaMain,
			wantRefKind:   scmfetch.RefDefault,
			wantResolved:  "main",
			wantFile:      "root.txt",
			wantContent:   "root-solo",
		},
		{
			name:         "dev.azure.com without _git is rejected",
			rawURL:       "https://dev.azure.com/acme/proj/repo",
			wantParseErr: scmfetch.KindInvalidSource,
		},
		{
			name:         "legacy visualstudio.com without _git is rejected",
			rawURL:       "https://acme.visualstudio.com/proj/repo",
			wantParseErr: scmfetch.KindInvalidSource,
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			src, err := client.ParseWebURL(tc.rawURL)
			if tc.wantParseErr != "" {
				assertErrorKind(t, err, tc.wantParseErr)
				return
			}
			if err != nil {
				t.Fatalf("ParseWebURL(%q): %v", tc.rawURL, err)
			}
			if src.Repo.Provider != scm.AzureDevOps || src.Repo.Host != "dev.azure.com" {
				t.Fatalf("Repo = %+v, want AzureDevOps dev.azure.com", src.Repo)
			}
			if !slices.Equal(src.Repo.Path, tc.wantRepoPath) {
				t.Errorf("Repo.Path = %v, want %v", src.Repo.Path, tc.wantRepoPath)
			}
			if src.Ref != tc.wantSourceRef {
				t.Errorf("Source.Ref = %q, want %q", src.Ref, tc.wantSourceRef)
			}
			if src.Path != tc.wantSourcePath {
				t.Errorf("Source.Path = %q, want %q", src.Path, tc.wantSourcePath)
			}

			resolved, outSrc, err := client.ResolveRef(ctx, src, scmfetch.Credential{})
			if tc.wantResolveErr != "" {
				assertErrorKind(t, err, tc.wantResolveErr)
				return
			}
			if err != nil {
				t.Fatalf("ResolveRef: %v", err)
			}
			if resolved.CommitSHA != tc.wantCommitSHA || resolved.Kind != tc.wantRefKind || resolved.Ref != tc.wantResolved {
				t.Fatalf("ResolvedRef = %+v, want {SHA:%s Ref:%s Kind:%s}", resolved, tc.wantCommitSHA, tc.wantResolved, tc.wantRefKind)
			}
			if outSrc.Ref != tc.wantResolved {
				t.Errorf("resolved Source.Ref = %q, want %q", outSrc.Ref, tc.wantResolved)
			}

			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatalf("OpenRoot: %v", err)
			}
			defer func() { _ = root.Close() }()

			res, err := client.FetchFolder(ctx, src, scmfetch.Credential{}, root, testLimits())
			if err != nil {
				t.Fatalf("FetchFolder: %v", err)
			}
			if res.CommitSHA != tc.wantCommitSHA || res.Strategy != scmfetch.StrategyZip {
				t.Errorf("FolderResult = %+v, want sha=%s strategy=zip", res, tc.wantCommitSHA)
			}
			got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(tc.wantFile)))
			if err != nil || string(got) != tc.wantContent {
				t.Fatalf("file %q = %q (err=%v), want %q", tc.wantFile, string(got), err, tc.wantContent)
			}
		})
	}
}
