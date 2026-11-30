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

package bitbucketfetch

import (
	"context"
	"io"
	"os"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

var _ scmfetch.Fetcher = (*Fetcher)(nil)

// Fetcher wraps *Client as an scmfetch.Fetcher for symmetry with
// githubfetch.Fetcher and gitlabfetch.Fetcher when registering providers in
// scmfetch.Registry.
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

// Register registers a Bitbucket Fetcher backed by c (or New(Options{}) if nil)
// on r.
func Register(r *scmfetch.Registry, c *Client) {
	if r == nil {
		return
	}
	r.Register(NewFetcher(c))
}

func (f *Fetcher) client() *Client {
	if f == nil || f.Client == nil {
		return New(Options{})
	}
	return f.Client
}

// Provider returns scm.Bitbucket.
func (f *Fetcher) Provider() scm.Provider {
	return f.client().Provider()
}

// AllowedHosts returns the Bitbucket endpoint's fixed set of allowed hostnames.
func (f *Fetcher) AllowedHosts() []string {
	return f.client().AllowedHosts()
}

// ParseWebURL parses a Bitbucket Cloud web URL into an scmfetch.Source.
func (f *Fetcher) ParseWebURL(raw string) (scmfetch.Source, error) {
	return f.client().ParseWebURL(raw)
}

// ResolveRef resolves s to a verified commit SHA and disambiguated Source.
func (f *Fetcher) ResolveRef(ctx context.Context, s scmfetch.Source, c scmfetch.Credential) (scmfetch.ResolvedRef, scmfetch.Source, error) {
	return f.client().ResolveRef(ctx, s, c)
}

// ListTree lists the recursive tree for s.Path at commitSHA.
func (f *Fetcher) ListTree(ctx context.Context, s scmfetch.Source, commitSHA string, c scmfetch.Credential, l scmfetch.Limits) (scmfetch.Tree, error) {
	return f.client().ListTree(ctx, s, commitSHA, c, l)
}

// FetchFile streams one raw file at commitSHA into w with a mid-stream byte cap.
func (f *Fetcher) FetchFile(ctx context.Context, s scmfetch.Source, commitSHA string, file scmfetch.File, c scmfetch.Credential, w io.Writer) error {
	return f.client().FetchFile(ctx, s, commitSHA, file, c, w)
}

// FetchFolder resolves s, lists its tree, and extracts its files into dst.
func (f *Fetcher) FetchFolder(ctx context.Context, s scmfetch.Source, c scmfetch.Credential, dst *os.Root, l scmfetch.Limits) (scmfetch.FolderResult, error) {
	return f.client().FetchFolder(ctx, s, c, dst, l)
}
