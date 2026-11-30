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
	"io"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

var _ scmfetch.Fetcher = (*Fetcher)(nil)

// Fetcher adapts *Client to scmfetch.Fetcher so callers can dispatch GitHub
// alongside other SCM providers through scmfetch.Registry with behavior
// identical to direct Client calls.
type Fetcher struct {
	Client *Client
}

// NewFetcher wraps c as an scmfetch.Fetcher. If c is nil, New(Options{}) is used.
func NewFetcher(c *Client) *Fetcher {
	if c == nil {
		c = New(Options{})
	}
	return &Fetcher{Client: c}
}

func (f *Fetcher) client() *Client {
	if f == nil || f.Client == nil {
		return New(Options{})
	}
	return f.Client
}

// Provider returns scm.GitHub.
func (f *Fetcher) Provider() scm.Provider {
	return scm.GitHub
}

// AllowedHosts returns the GitHub endpoint's fixed set of allowed hostnames.
func (f *Fetcher) AllowedHosts() []string {
	return f.client().Endpoint().AllowedHosts()
}

// ParseWebURL parses a GitHub web folder URL into an scmfetch.Source.
func (f *Fetcher) ParseWebURL(raw string) (scmfetch.Source, error) {
	s, err := ParseURL(raw)
	if err != nil {
		return scmfetch.Source{}, err
	}
	host := strings.ToLower(f.client().Endpoint().WebHost)
	if host == "" {
		host = defaultWebHost
	}
	return scmfetch.Source{
		Repo: scm.Repo{
			Provider: scm.GitHub,
			Host:     host,
			Path:     scm.RepoPath{s.Owner, s.Repo},
		},
		Ref:          s.Ref,
		Path:         s.Path,
		RefAmbiguous: s.RefAmbiguous,
	}, nil
}

// ResolveRef resolves s to a commit SHA and disambiguated scmfetch.Source.
func (f *Fetcher) ResolveRef(ctx context.Context, s scmfetch.Source, c Credential) (ResolvedRef, scmfetch.Source, error) {
	ghSrc, err := toGitHubSource(s)
	if err != nil {
		return ResolvedRef{}, s, err
	}
	res, resolvedGH, err := f.client().ResolveRef(ctx, ghSrc, c)
	if err != nil {
		return ResolvedRef{}, s, err
	}
	out := s
	out.Ref = resolvedGH.Ref
	out.Path = resolvedGH.Path
	out.RefAmbiguous = resolvedGH.RefAmbiguous
	return res, out, nil
}

// ListTree lists the recursive git tree for s.Path at commitSHA.
func (f *Fetcher) ListTree(ctx context.Context, s scmfetch.Source, commitSHA string, c Credential, l Limits) (Tree, error) {
	ghSrc, err := toGitHubSource(s)
	if err != nil {
		return Tree{}, err
	}
	return f.client().ListTree(ctx, ghSrc, commitSHA, c, l)
}

// FetchFile streams one raw file at commitSHA into w with blob verification.
func (f *Fetcher) FetchFile(ctx context.Context, s scmfetch.Source, commitSHA string, file File, c Credential, w io.Writer) error {
	ghSrc, err := toGitHubSource(s)
	if err != nil {
		return err
	}
	return f.client().FetchFile(ctx, ghSrc, commitSHA, file, c, w)
}

// FetchFolder resolves s, lists its tree, and materializes its files into dst.
func (f *Fetcher) FetchFolder(ctx context.Context, s scmfetch.Source, c Credential, dst *os.Root, l Limits) (FolderResult, error) {
	ghSrc, err := toGitHubSource(s)
	if err != nil {
		return FolderResult{}, err
	}
	return f.client().FetchFolder(ctx, ghSrc, c, dst, l)
}

func toGitHubSource(s scmfetch.Source) (Source, error) {
	if s.Repo.Provider != "" && s.Repo.Provider != scm.GitHub {
		return Source{}, &Error{Kind: KindInvalidSource, Provider: scm.GitHub, Hint: "source is not a GitHub repository"}
	}
	if len(s.Repo.Path) != 2 || s.Repo.Path[0] == "" || s.Repo.Path[1] == "" {
		return Source{}, &Error{Kind: KindInvalidSource, Provider: scm.GitHub, Hint: "missing owner or repo"}
	}
	return Source{
		Owner:        s.Repo.Path[0],
		Repo:         s.Repo.Path[1],
		Ref:          s.Ref,
		Path:         s.Path,
		RefAmbiguous: s.RefAmbiguous,
	}, nil
}
