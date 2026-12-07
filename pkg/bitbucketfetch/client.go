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
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/util/rootopen"
)

const (
	maxAPIResponseBytes  = 4 << 20 // 4 MiB cap per JSON API page
	maxErrorPeekBytes    = 4 << 10 // 4 KiB cap for non-2xx error body sniffing
	maxRetryBackoff      = 30 * time.Second
	maxTreePages         = 200
	maxRefSearchPages    = 10
	defaultTreePageLen   = 100
	defaultTreeMaxDepth  = 100
	defaultSearchPageLen = 100
	topDirSHAPrefixLen   = 12
)

var _ scmfetch.Fetcher = (*Client)(nil)

// Options configures a Bitbucket Cloud Client.
type Options struct {
	Endpoint Endpoint
	Doer     scmfetch.Doer
	Cooldown *scmfetch.Cooldown
	Clock    func() time.Time
	// MaxRetries caps transient 5xx and network retries per HTTP call (0 means
	// no retries; negative values are treated as 0).
	MaxRetries int
	// RawMaxFiles sets the default maximum file count for the per-file raw
	// strategy in FetchFolder when Limits.RawMaxFiles is zero (0 defaults to
	// scmfetch.DefaultRawMaxFiles; negative disables raw and forces tarball).
	RawMaxFiles int
	// RawMaxBytes sets the default maximum total bytes for the per-file raw
	// strategy in FetchFolder when Limits.RawMaxBytes is zero (0 defaults to
	// scmfetch.DefaultRawMaxBytes; negative disables raw and forces tarball).
	RawMaxBytes int64
	// RawConcurrency bounds concurrent per-file raw downloads in FetchFolder
	// (<= 0 defaults to scmfetch.DefaultRawConcurrency).
	RawConcurrency int
}

// Client resolves refs, lists trees, and fetches files and folders from
// Bitbucket Cloud (api.bitbucket.org / bitbucket.org).
type Client struct {
	endpoint       Endpoint
	doer           scmfetch.Doer
	cooldown       *scmfetch.Cooldown
	clock          func() time.Time
	maxRetries     int
	rawMaxFiles    int
	rawMaxBytes    int64
	rawConcurrency int
}

// defaultCooldown is the package-level Bitbucket rate-limit cooldown tracker
// used when Options.Cooldown is nil, kept separate from scmfetch.SharedCooldown()
// and gitlabfetch's cooldown so Bitbucket rate limits never throttle other
// providers (and vice versa).
var defaultCooldown = scmfetch.NewCooldown(nil)

// New constructs a Client with defaults for omitted fields.
func New(opts Options) *Client {
	ep := opts.Endpoint.withDefaults()
	cd := opts.Cooldown
	if cd == nil {
		cd = defaultCooldown
	}
	clk := opts.Clock
	if clk == nil {
		clk = time.Now
	}
	retries := opts.MaxRetries
	if retries < 0 {
		retries = 0
	}
	return &Client{
		endpoint:       ep,
		doer:           opts.Doer,
		cooldown:       cd,
		clock:          clk,
		maxRetries:     retries,
		rawMaxFiles:    opts.RawMaxFiles,
		rawMaxBytes:    opts.RawMaxBytes,
		rawConcurrency: opts.RawConcurrency,
	}
}

// Endpoint returns the client's effective Endpoint.
func (c *Client) Endpoint() Endpoint { return c.endpoint }

// Doer returns the underlying HTTP Doer configured on this client.
func (c *Client) Doer() scmfetch.Doer { return c.doer }

// Provider returns scm.Bitbucket.
func (c *Client) Provider() scm.Provider { return scm.Bitbucket }

// AllowedHosts returns the fixed list of exact hostnames this client may contact.
func (c *Client) AllowedHosts() []string { return c.endpoint.AllowedHosts() }

// ParseWebURL parses a Bitbucket Cloud web URL against this client's WebHost.
func (c *Client) ParseWebURL(raw string) (scmfetch.Source, error) {
	return parseWebURLForHost(raw, c.endpoint.WebHost)
}

func validateSource(s scmfetch.Source) (string, error) {
	if s.Repo.Provider != "" && s.Repo.Provider != scm.Bitbucket {
		return "", &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Hint: "source is not a Bitbucket repository"}
	}
	if len(s.Repo.Path) != 2 {
		return "", &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Hint: "missing workspace or repository"}
	}
	for _, seg := range s.Repo.Path {
		if seg == "" {
			return "", &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Hint: "empty repository path segment"}
		}
	}
	return s.Repo.Path.String(), nil
}

// ResolveRef resolves s to a verified 40-hex commit SHA and returns the
// disambiguated Source (with Ref and Path finalized and RefAmbiguous cleared).
//
//   - Ambiguous /src/<rest>: queries 2.0/repositories/{ws}/{repo}/refs with a
//     BBQL OR of exact candidate prefix names (name="<p1>" OR name="<p1>/<p2>"
//     ...) with bounded pages and picks the longest matching segment prefix
//     (branch preferred over tag on tie). Fails with KindTooLarge if the page
//     cap is hit with more pages remaining.
//   - Empty ref: queries 2.0/repositories/{ws}/{repo} for mainbranch.name, then
//     resolves it to a commit SHA.
//   - Full 40-hex SHA: verified against 2.0/repositories/{ws}/{repo}/commit/{sha}.
//   - Slashed ref: resolved via 2.0/repositories/{ws}/{repo}/refs?q=name="<ref>"
//     because Bitbucket Cloud's /commit/{ref} rejects slashed branch/tag names.
//   - Simple ref: queries 2.0/repositories/{ws}/{repo}/commit/{ref}.
func (c *Client) ResolveRef(ctx context.Context, s scmfetch.Source, cred scmfetch.Credential) (scmfetch.ResolvedRef, scmfetch.Source, error) {
	repoSlug, err := validateSource(s)
	if err != nil {
		return scmfetch.ResolvedRef{}, s, err
	}

	if len(s.RefAmbiguous) > 0 {
		matched, sha, kind, rest, err := c.disambiguateRef(ctx, s, repoSlug, cred)
		if err != nil {
			return scmfetch.ResolvedRef{}, s, err
		}
		resolved := s
		resolved.Ref = matched
		resolved.Path = strings.Join(rest, "/")
		resolved.RefAmbiguous = nil
		if scmfetch.IsFullCommitSHA(sha) {
			return scmfetch.ResolvedRef{
				CommitSHA: sha,
				Ref:       matched,
				Kind:      kind,
			}, resolved, nil
		}
		res, err := c.resolveNamedRef(ctx, resolved, repoSlug, matched, kind, cred)
		if err != nil {
			return scmfetch.ResolvedRef{}, s, err
		}
		return res, resolved, nil
	}

	if s.Ref == "" {
		defBranch, err := c.fetchDefaultBranch(ctx, s, repoSlug, cred)
		if err != nil {
			return scmfetch.ResolvedRef{}, s, err
		}
		resolved := s
		resolved.Ref = defBranch
		res, err := c.resolveNamedRef(ctx, resolved, repoSlug, defBranch, scmfetch.RefDefault, cred)
		if err != nil {
			return scmfetch.ResolvedRef{}, s, err
		}
		return res, resolved, nil
	}

	kind := scmfetch.RefBranch
	if scmfetch.IsFullCommitSHA(s.Ref) {
		kind = scmfetch.RefSHA
	}
	res, err := c.resolveNamedRef(ctx, s, repoSlug, s.Ref, kind, cred)
	if err != nil {
		return scmfetch.ResolvedRef{}, s, err
	}
	return res, s, nil
}

func (c *Client) resolveNamedRef(ctx context.Context, s scmfetch.Source, repoSlug, ref string, kind scmfetch.RefKind, cred scmfetch.Credential) (scmfetch.ResolvedRef, error) {
	if kind != scmfetch.RefSHA && strings.Contains(ref, "/") {
		return c.resolveExactRef(ctx, s, repoSlug, ref, kind, cred)
	}
	return c.resolveCommitSHA(ctx, s, repoSlug, ref, kind, cred)
}

func (c *Client) fetchDefaultBranch(ctx context.Context, s scmfetch.Source, repoSlug string, cred scmfetch.Credential) (string, error) {
	u := c.endpoint.repoAPIURL(s.Repo)
	body, err := c.doJSON(ctx, u, repoSlug, cred, 1<<20)
	if err != nil {
		return "", err
	}
	var meta struct {
		MainBranch *struct {
			Name string `json:"name"`
		} `json:"mainbranch"`
	}
	if err := json.Unmarshal(body, &meta); err != nil {
		return "", &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "invalid repository metadata response", Err: err}
	}
	if meta.MainBranch == nil || strings.TrimSpace(meta.MainBranch.Name) == "" {
		return "", &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "repository metadata missing mainbranch"}
	}
	return strings.TrimSpace(meta.MainBranch.Name), nil
}

func (c *Client) resolveCommitSHA(ctx context.Context, s scmfetch.Source, repoSlug, ref string, kind scmfetch.RefKind, cred scmfetch.Credential) (scmfetch.ResolvedRef, error) {
	u := c.endpoint.repoAPIURL(s.Repo) + "/commit/" + url.PathEscape(ref)
	body, err := c.doJSON(ctx, u, repoSlug, cred, 1<<20)
	if err != nil {
		return scmfetch.ResolvedRef{}, err
	}
	var commit struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal(body, &commit); err != nil {
		return scmfetch.ResolvedRef{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "invalid commit response", Err: err}
	}
	sha := strings.ToLower(strings.TrimSpace(commit.Hash))
	if !scmfetch.IsFullCommitSHA(sha) {
		return scmfetch.ResolvedRef{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "invalid commit SHA in response"}
	}
	if kind == scmfetch.RefSHA && sha != strings.ToLower(ref) {
		return scmfetch.ResolvedRef{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "resolved commit SHA does not match requested SHA"}
	}
	return scmfetch.ResolvedRef{
		CommitSHA: sha,
		Ref:       ref,
		Kind:      kind,
	}, nil
}

type bitbucketRefEntry struct {
	Type   string `json:"type"`
	Name   string `json:"name"`
	Target struct {
		Hash string `json:"hash"`
	} `json:"target"`
}

type bitbucketRefPage struct {
	Next   string              `json:"next"`
	Values []bitbucketRefEntry `json:"values"`
}

func (c *Client) resolveExactRef(ctx context.Context, s scmfetch.Source, repoSlug, ref string, defaultKind scmfetch.RefKind, cred scmfetch.Credential) (scmfetch.ResolvedRef, error) {
	baseRefsURL := c.endpoint.repoAPIURL(s.Repo) + "/refs"
	baseParsed, err := url.Parse(baseRefsURL)
	if err != nil {
		return scmfetch.ResolvedRef{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "invalid endpoint URL"}
	}
	q := url.Values{}
	q.Set("q", `name="`+escapeBitbucketQueryValue(ref)+`"`)
	q.Set("pagelen", strconv.Itoa(defaultSearchPageLen))
	nextURL := baseRefsURL + "?" + q.Encode()

	visited := make(map[string]struct{})
	var (
		foundSHA  string
		foundKind scmfetch.RefKind
	)
	for page := 0; nextURL != ""; page++ {
		if page >= maxRefSearchPages {
			return scmfetch.ResolvedRef{}, &scmfetch.Error{
				Kind:     scmfetch.KindTooLarge,
				Provider: scm.Bitbucket,
				Repo:     repoSlug,
				Hint:     "repository has too many matching refs to resolve",
			}
		}
		if _, dup := visited[nextURL]; dup {
			return scmfetch.ResolvedRef{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "pagination loop detected"}
		}
		visited[nextURL] = struct{}{}

		body, reqErr := c.doJSON(ctx, nextURL, repoSlug, cred, maxAPIResponseBytes)
		if reqErr != nil {
			return scmfetch.ResolvedRef{}, reqErr
		}
		var resp bitbucketRefPage
		if decErr := json.Unmarshal(body, &resp); decErr != nil {
			return scmfetch.ResolvedRef{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "invalid ref search response", Err: decErr}
		}
		for _, e := range resp.Values {
			if e.Name != ref {
				continue
			}
			sha := strings.ToLower(strings.TrimSpace(e.Target.Hash))
			if !scmfetch.IsFullCommitSHA(sha) {
				continue
			}
			k := refKindFromBitbucketType(e.Type, defaultKind)
			if foundSHA == "" || (k == scmfetch.RefBranch && foundKind != scmfetch.RefBranch) {
				foundSHA = sha
				foundKind = k
			}
		}
		if resp.Next == "" {
			break
		}
		validated, valErr := validateNextURL(resp.Next, baseParsed)
		if valErr != nil {
			return scmfetch.ResolvedRef{}, &scmfetch.Error{Kind: scmfetch.KindUnreachable, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "invalid pagination link"}
		}
		nextURL = validated
	}
	if foundSHA == "" {
		return scmfetch.ResolvedRef{}, &scmfetch.Error{
			Kind:     scmfetch.KindNotFound,
			Provider: scm.Bitbucket,
			Status:   http.StatusNotFound,
			Repo:     repoSlug,
			CredKind: cred.Kind,
			Hint:     cred.Hint,
		}
	}
	if defaultKind == scmfetch.RefDefault {
		foundKind = scmfetch.RefDefault
	}
	return scmfetch.ResolvedRef{
		CommitSHA: foundSHA,
		Ref:       ref,
		Kind:      foundKind,
	}, nil
}

func (c *Client) disambiguateRef(ctx context.Context, s scmfetch.Source, repoSlug string, cred scmfetch.Credential) (refName, sha string, kind scmfetch.RefKind, pathRest []string, err error) {
	baseRefsURL := c.endpoint.repoAPIURL(s.Repo) + "/refs"
	baseParsed, parseErr := url.Parse(baseRefsURL)
	if parseErr != nil {
		return "", "", "", nil, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "invalid endpoint URL"}
	}

	candidates := make([]string, len(s.RefAmbiguous))
	for i := range s.RefAmbiguous {
		candidates[i] = strings.Join(s.RefAmbiguous[:i+1], "/")
	}

	const maxTermsPerQuery = 20
	bestSegs := 0
	bestIsBranch := false

	for start := 0; start < len(candidates); start += maxTermsPerQuery {
		end := start + maxTermsPerQuery
		if end > len(candidates) {
			end = len(candidates)
		}
		terms := make([]string, 0, end-start)
		for _, cand := range candidates[start:end] {
			terms = append(terms, `name="`+escapeBitbucketQueryValue(cand)+`"`)
		}
		q := url.Values{}
		q.Set("q", strings.Join(terms, " OR "))
		q.Set("pagelen", strconv.Itoa(defaultSearchPageLen))
		nextURL := baseRefsURL + "?" + q.Encode()

		visited := make(map[string]struct{})
		for page := 0; nextURL != ""; page++ {
			if page >= maxRefSearchPages {
				return "", "", "", nil, &scmfetch.Error{
					Kind:     scmfetch.KindTooLarge,
					Provider: scm.Bitbucket,
					Repo:     repoSlug,
					Hint:     "repository has too many matching refs to disambiguate",
				}
			}
			if _, dup := visited[nextURL]; dup {
				return "", "", "", nil, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "pagination loop detected"}
			}
			visited[nextURL] = struct{}{}

			body, reqErr := c.doJSON(ctx, nextURL, repoSlug, cred, maxAPIResponseBytes)
			if reqErr != nil {
				return "", "", "", nil, reqErr
			}
			var resp bitbucketRefPage
			if decErr := json.Unmarshal(body, &resp); decErr != nil {
				return "", "", "", nil, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "invalid ref search response", Err: decErr}
			}
			for _, e := range resp.Values {
				if e.Name == "" {
					continue
				}
				nameSegs := strings.Split(e.Name, "/")
				if len(nameSegs) > len(s.RefAmbiguous) {
					continue
				}
				if !scmfetch.SegmentsMatchPrefix(s.RefAmbiguous, nameSegs) {
					continue
				}
				isBranch := strings.EqualFold(e.Type, "branch")
				if len(nameSegs) > bestSegs || (len(nameSegs) == bestSegs && isBranch && !bestIsBranch) {
					bestSegs = len(nameSegs)
					bestIsBranch = isBranch
					refName = e.Name
					sha = strings.ToLower(strings.TrimSpace(e.Target.Hash))
					kind = refKindFromBitbucketType(e.Type, scmfetch.RefBranch)
					pathRest = s.RefAmbiguous[len(nameSegs):]
				}
			}
			if resp.Next == "" {
				break
			}
			validated, valErr := validateNextURL(resp.Next, baseParsed)
			if valErr != nil {
				return "", "", "", nil, &scmfetch.Error{Kind: scmfetch.KindUnreachable, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "invalid pagination link"}
			}
			nextURL = validated
		}
	}

	if bestSegs > 0 {
		return refName, sha, kind, pathRest, nil
	}
	return "", "", "", nil, &scmfetch.Error{
		Kind:     scmfetch.KindNotFound,
		Provider: scm.Bitbucket,
		Status:   http.StatusNotFound,
		Repo:     repoSlug,
		CredKind: cred.Kind,
		Hint:     cred.Hint,
	}
}

func refKindFromBitbucketType(typ string, fallback scmfetch.RefKind) scmfetch.RefKind {
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case "branch":
		return scmfetch.RefBranch
	case "tag":
		return scmfetch.RefTag
	default:
		return fallback
	}
}

type bitbucketSrcEntry struct {
	Type       string   `json:"type"`
	Path       string   `json:"path"`
	Size       int64    `json:"size"`
	Attributes []string `json:"attributes"`
}

type bitbucketSrcPage struct {
	Next   string              `json:"next"`
	Values []bitbucketSrcEntry `json:"values"`
}

// ListTree lists the recursive repository tree for s.Path at commitSHA via
// 2.0/repositories/{ws}/{repo}/src/{sha}/{path}?max_depth=... with bounded
// pagination. File.Size is populated from the listing; File.BlobSHA is empty
// (Bitbucket's src listing omits git blob SHAs).
func (c *Client) ListTree(ctx context.Context, s scmfetch.Source, commitSHA string, cred scmfetch.Credential, l scmfetch.Limits) (scmfetch.Tree, error) {
	repoSlug, err := validateSource(s)
	if err != nil {
		return scmfetch.Tree{}, err
	}
	if !scmfetch.IsFullCommitSHA(commitSHA) {
		return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "commit SHA must be a full 40-character lowercase hex SHA"}
	}
	l = l.WithDefaults()

	subPath := strings.Trim(s.Path, "/")
	baseTreeURL := c.endpoint.repoAPIURL(s.Repo) + "/src/" + commitSHA + "/"
	if subPath != "" {
		baseTreeURL += escapePathSegments(subPath)
	}
	baseParsed, err := url.Parse(baseTreeURL)
	if err != nil {
		return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "invalid endpoint URL"}
	}

	q := url.Values{}
	q.Set("max_depth", strconv.Itoa(defaultTreeMaxDepth))
	q.Set("pagelen", strconv.Itoa(defaultTreePageLen))
	nextURL := baseTreeURL + "?" + q.Encode()

	var (
		files           []scmfetch.File
		totalBytes      int64
		totalRawEntries int
	)
	visited := make(map[string]struct{})

	for page := 0; nextURL != ""; page++ {
		if page >= maxTreePages {
			return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "repository tree pagination exceeds limit"}
		}
		if _, dup := visited[nextURL]; dup {
			return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "pagination loop detected"}
		}
		visited[nextURL] = struct{}{}

		body, reqErr := c.doTreePageJSON(ctx, nextURL, repoSlug, cred, subPath != "")
		if reqErr != nil {
			return scmfetch.Tree{}, reqErr
		}
		var resp bitbucketSrcPage
		if decErr := json.Unmarshal(body, &resp); decErr != nil {
			return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "invalid repository tree response", Err: decErr}
		}
		totalRawEntries += len(resp.Values)

		for _, e := range resp.Values {
			rel := strings.Trim(e.Path, "/")
			if subPath != "" {
				if rel == subPath {
					continue
				}
				if !strings.HasPrefix(rel, subPath+"/") {
					continue
				}
				rel = strings.TrimPrefix(rel, subPath+"/")
			}
			if !scmfetch.ValidRelativePath(rel) {
				return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindUnsupportedContent, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "unsafe path in repository tree"}
			}
			if scmfetch.HasDotGitSegment(rel) {
				continue
			}

			if slices.Contains(e.Attributes, "subrepository") {
				if l.OnSubmodule == scmfetch.PolicyReject {
					return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindUnsupportedContent, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "repository contains a submodule"}
				}
				continue
			}
			if slices.Contains(e.Attributes, "link") {
				if l.OnSymlink == scmfetch.PolicyReject {
					return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindUnsupportedContent, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "repository contains a symlink"}
				}
				continue
			}

			switch e.Type {
			case "commit_directory":
				continue
			case "commit_file":
				// Handled below.
			default:
				continue
			}

			if l.MaxNameBytes > 0 && len(rel) > l.MaxNameBytes {
				return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "file path exceeds maximum name length"}
			}
			if e.Size < 0 {
				return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "negative file size in repository tree"}
			}
			if l.MaxFileBytes > 0 && e.Size > l.MaxFileBytes {
				return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "file exceeds maximum file size"}
			}
			totalBytes += e.Size
			if l.MaxTotal > 0 && totalBytes > l.MaxTotal {
				return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "directory exceeds maximum total size"}
			}

			var mode os.FileMode = 0o644
			if slices.Contains(e.Attributes, "executable") {
				mode = 0o755
			}
			files = append(files, scmfetch.File{
				Path: rel,
				Mode: mode,
				Size: e.Size,
			})
			if l.MaxFiles > 0 && len(files) > l.MaxFiles {
				return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "directory exceeds maximum file count"}
			}
		}

		if resp.Next == "" {
			break
		}
		validated, valErr := validateNextURL(resp.Next, baseParsed)
		if valErr != nil {
			return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindUnreachable, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "invalid pagination link"}
		}
		nextURL = validated
	}

	if subPath != "" && totalRawEntries == 0 {
		return scmfetch.Tree{}, &scmfetch.Error{
			Kind:     scmfetch.KindNotFound,
			Provider: scm.Bitbucket,
			Status:   http.StatusNotFound,
			Repo:     repoSlug,
			CredKind: cred.Kind,
			Hint:     "source folder not found at commit",
		}
	}

	return scmfetch.Tree{
		Files: files,
	}, nil
}

// FetchFile downloads a single raw file at commitSHA via
// 2.0/repositories/{ws}/{repo}/src/{sha}/{path}, enforcing a mid-stream byte
// limit (f.Size when non-negative, else scmfetch.DefaultFetchFileMaxBytes).
func (c *Client) FetchFile(ctx context.Context, s scmfetch.Source, commitSHA string, f scmfetch.File, cred scmfetch.Credential, w io.Writer) error {
	repoSlug, err := validateSource(s)
	if err != nil {
		return err
	}
	if !scmfetch.IsFullCommitSHA(commitSHA) {
		return &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.Bitbucket, Repo: repoSlug, Hint: "commit SHA must be a full 40-character lowercase hex SHA"}
	}
	if !scmfetch.ValidRelativePath(f.Path) {
		return &scmfetch.Error{Kind: scmfetch.KindUnsupportedContent, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "unsafe file path"}
	}

	fullPath := strings.Trim(f.Path, "/")
	if sub := strings.Trim(s.Path, "/"); sub != "" {
		fullPath = sub + "/" + fullPath
	}

	byteCap := int64(scmfetch.DefaultFetchFileMaxBytes)
	expectExactSize := f.Size >= 0
	if expectExactSize {
		byteCap = f.Size
	}
	reqMaxBytes := byteCap
	if reqMaxBytes <= 0 {
		reqMaxBytes = 1
	}

	u := c.endpoint.repoAPIURL(s.Repo) + "/src/" + commitSHA + "/" + escapePathSegments(fullPath)
	resp, err := c.doAPI(ctx, scmfetch.Request{URL: u, MaxBytes: reqMaxBytes}, repoSlug, cred)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	capR := &scmfetch.StreamCapReader{R: resp.Body, Remaining: byteCap}
	wt := &writeErrTracker{w: w}
	n, copyErr := io.Copy(wt, capR)
	if copyErr != nil {
		if wt.err != nil {
			return wt.err
		}
		if errors.Is(copyErr, scmfetch.ErrStreamTooLarge) {
			return &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "raw file exceeds size limit"}
		}
		return ClassifyRemoteFetchError(copyErr, repoSlug, cred, c.clock())
	}
	if expectExactSize && n != f.Size {
		return &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "raw file size does not match listing"}
	}
	return nil
}

// FetchFolder resolves s, lists its tree, and materializes its files into dst
// (*os.Root) exclusively through pkg/scmfetch.
//
// Authenticated fetches always use the per-file API raw strategy
// (api.bitbucket.org src/{sha}/{path} via scmfetch.WriteRawFiles) within the
// configured Limits (MaxFiles, MaxTotal, MaxFileBytes), regardless of
// RawMaxFiles/RawMaxBytes, because bitbucket.org /get/{sha}.tar.gz rejects
// Bearer access tokens. Anonymous fetches use the raw strategy when within
// RawMaxFiles/RawMaxBytes and fall back to bitbucket.org/{ws}/{repo}/get/{sha}.tar.gz
// via scmfetch.ExtractTarGz (with PAX commit SHA, top-dir SHA prefix, and
// listing size verification) for larger folders. On any error, newly created
// entries in dst are removed so nothing is left behind.
func (c *Client) FetchFolder(ctx context.Context, s scmfetch.Source, cred scmfetch.Credential, dst *os.Root, l scmfetch.Limits) (scmfetch.FolderResult, error) {
	l = l.WithDefaults()
	if l.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, l.Timeout)
		defer cancel()
	}

	resolved, resolvedSrc, err := c.ResolveRef(ctx, s, cred)
	if err != nil {
		return scmfetch.FolderResult{}, err
	}

	tree, err := c.ListTree(ctx, resolvedSrc, resolved.CommitSHA, cred, l)
	if err != nil {
		return scmfetch.FolderResult{}, err
	}

	repoSlug, err := validateSource(resolvedSrc)
	if err != nil {
		return scmfetch.FolderResult{}, err
	}

	// Authenticated fetches always use api.bitbucket.org per-file raw downloads
	// (bounded by Limits.MaxFiles/MaxTotal/MaxFileBytes, already checked by
	// ListTree and re-checked by WriteRawFiles). Tarball /get/ is anonymous-only.
	if !cred.IsAnonymous() || scmfetch.ShouldUseRaw(&tree, l, c.rawMaxFiles, c.rawMaxBytes) {
		res, err := scmfetch.WriteRawFiles(ctx, &tree, dst, scmfetch.RawWriteOptions{
			Provider:    scm.Bitbucket,
			Repo:        repoSlug,
			CredKind:    cred.Kind,
			Limits:      l,
			Concurrency: c.rawConcurrency,
			Fetch: func(fileCtx context.Context, f scmfetch.File, w io.Writer) error {
				return c.FetchFile(fileCtx, resolvedSrc, resolved.CommitSHA, f, cred, w)
			},
		})
		if err != nil {
			return scmfetch.FolderResult{}, err
		}
		return scmfetch.FolderResult{
			CommitSHA: resolved.CommitSHA,
			Ref:       resolvedSrc.Ref,
			TreeSHA:   tree.TreeSHA,
			Files:     res.Files,
			Bytes:     res.Bytes,
			Strategy:  scmfetch.StrategyRaw,
		}, nil
	}

	if l.MaxDownload <= 0 || l.MaxUnpacked <= 0 {
		return scmfetch.FolderResult{}, &scmfetch.Error{
			Kind:     scmfetch.KindTooLarge,
			Provider: scm.Bitbucket,
			Repo:     repoSlug,
			CredKind: cred.Kind,
			Hint:     "tarball fetch requires positive MaxDownload and MaxUnpacked limits",
		}
	}

	subPath := strings.Trim(resolvedSrc.Path, "/")
	u := c.endpoint.archiveURL(resolvedSrc.Repo, resolved.CommitSHA)

	resp, err := c.doAPI(ctx, scmfetch.Request{URL: u, MaxBytes: l.MaxDownload}, repoSlug, cred)
	if err != nil {
		return scmfetch.FolderResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if isHTMLResponse(resp.Header, nil) {
		return scmfetch.FolderResult{}, ClassifyStatus(resp.Status, resp.Header, nil, repoSlug, cred, c.clock())
	}

	body := &scmfetch.StreamCapReader{
		R:           resp.Body,
		Remaining:   l.MaxDownload,
		TooLargeErr: &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.Bitbucket, Repo: repoSlug, CredKind: cred.Kind, Hint: "archive download exceeds MaxDownload"},
	}

	// Peek initial bytes to catch HTML sign-in pages even if Content-Type was omitted.
	br := bufio.NewReaderSize(body, 64)
	peek, _ := br.Peek(16)
	if isHTMLResponse(resp.Header, peek) {
		return scmfetch.FolderResult{}, ClassifyStatus(resp.Status, resp.Header, peek, repoSlug, cred, c.clock())
	}

	preExisting := snapshotRootEntries(dst)

	res, err := scmfetch.ExtractTarGz(br, dst, scmfetch.TarExtractOptions{
		Provider:              scm.Bitbucket,
		Repo:                  repoSlug,
		SubPath:               subPath,
		ExpectedSHA:           resolved.CommitSHA,
		RequireTopDirContains: resolved.CommitSHA[:topDirSHAPrefixLen],
		Tree:                  &tree,
		Limits:                l,
	})
	if err != nil {
		cleanupNewRootEntries(dst, preExisting)
		return scmfetch.FolderResult{}, err
	}

	return scmfetch.FolderResult{
		CommitSHA: resolved.CommitSHA,
		Ref:       resolvedSrc.Ref,
		TreeSHA:   tree.TreeSHA,
		Files:     res.Files,
		Bytes:     res.Bytes,
		Skipped:   res.Skipped,
		Strategy:  scmfetch.StrategyTarball,
	}, nil
}

func (c *Client) doTreePageJSON(ctx context.Context, rawURL, repo string, cred scmfetch.Credential, hasSubPath bool) ([]byte, error) {
	hdr := http.Header{"Accept": {"application/json"}}
	resp, err := c.doAPI(ctx, scmfetch.Request{URL: rawURL, Header: hdr, MaxBytes: maxAPIResponseBytes}, repo, cred)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	// Bitbucket serves raw file bytes (with a non-JSON Content-Type such as
	// text/plain or text/html) when src/{sha}/{path} names a regular file
	// instead of a directory. Check Content-Type before reading the body or
	// sniffing for HTML sign-in pages so an .html file reports KindNotFound
	// rather than KindAuthRejected.
	if hasSubPath && resp.Header != nil {
		ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
		if ct != "" && !strings.Contains(ct, "json") {
			return nil, &scmfetch.Error{
				Kind:     scmfetch.KindNotFound,
				Provider: scm.Bitbucket,
				Status:   http.StatusNotFound,
				Repo:     repo,
				CredKind: cred.Kind,
				Hint:     "source path is not a directory",
			}
		}
	}

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if readErr != nil {
		return nil, ClassifyRemoteFetchError(readErr, repo, cred, c.clock())
	}
	if int64(len(body)) > maxAPIResponseBytes {
		return nil, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.Bitbucket, Repo: repo, CredKind: cred.Kind, Hint: "API response exceeds limit"}
	}
	if !hasSubPath && isHTMLResponse(resp.Header, body) {
		return nil, ClassifyStatus(resp.Status, resp.Header, body, repo, cred, c.clock())
	}
	return body, nil
}

func (c *Client) doJSON(ctx context.Context, rawURL, repo string, cred scmfetch.Credential, maxBytes int64) ([]byte, error) {
	body, _, err := c.doJSONWithHeader(ctx, rawURL, repo, cred, maxBytes)
	return body, err
}

func (c *Client) doJSONWithHeader(ctx context.Context, rawURL, repo string, cred scmfetch.Credential, maxBytes int64) ([]byte, http.Header, error) {
	hdr := http.Header{"Accept": {"application/json"}}
	resp, err := c.doAPI(ctx, scmfetch.Request{URL: rawURL, Header: hdr, MaxBytes: maxBytes}, repo, cred)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if readErr != nil {
		return nil, nil, ClassifyRemoteFetchError(readErr, repo, cred, c.clock())
	}
	if int64(len(body)) > maxBytes {
		return nil, nil, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.Bitbucket, Repo: repo, CredKind: cred.Kind, Hint: "API response exceeds limit"}
	}
	if isHTMLResponse(resp.Header, body) {
		return nil, nil, ClassifyStatus(resp.Status, resp.Header, body, repo, cred, c.clock())
	}
	return body, resp.Header, nil
}

func (c *Client) doAPI(ctx context.Context, req scmfetch.Request, repo string, cred scmfetch.Credential) (*scmfetch.Response, error) {
	if !cred.IsAnonymous() {
		u, err := url.Parse(req.URL)
		if err != nil || !strings.EqualFold(u.Hostname(), c.endpoint.APIHost()) {
			return nil, &scmfetch.Error{
				Kind:     scmfetch.KindUnreachable,
				Provider: scm.Bitbucket,
				Repo:     repo,
				CredKind: cred.Kind,
				Hint:     "credentials may only be sent to the Bitbucket API host",
			}
		}
		req.Authorization = scm.Bitbucket.APIAuth(cred.Token)
	}
	return c.do(ctx, req, repo, cred)
}

func (c *Client) activeCooldownError(scope, repo string, cred scmfetch.Credential) *scmfetch.Error {
	until, active := c.cooldown.Active(scope)
	if !active {
		return nil
	}
	ra := until.Sub(c.clock())
	if ra < 0 {
		ra = 0
	}
	return &scmfetch.Error{
		Kind:       scmfetch.KindRateLimited,
		Provider:   scm.Bitbucket,
		Status:     http.StatusTooManyRequests,
		RetryAfter: ra,
		Repo:       repo,
		CredKind:   cred.Kind,
		Hint:       cred.Hint,
	}
}

func (c *Client) do(ctx context.Context, req scmfetch.Request, repo string, cred scmfetch.Credential) (*scmfetch.Response, error) {
	if c.doer == nil {
		return nil, &scmfetch.Error{Kind: scmfetch.KindUnreachable, Provider: scm.Bitbucket, Repo: repo, Hint: "no HTTP transport configured"}
	}
	scope := cred.EffectiveScope()
	if err := c.activeCooldownError(scope, repo, cred); err != nil {
		return nil, err
	}

	attempts := c.maxRetries + 1
	if attempts < 1 {
		attempts = 1
	}

	var (
		lastErr           *scmfetch.Error
		lastRetryAfterRaw string
		lastRetryAfter    time.Duration
		hasRetryAfter     bool
	)
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if err := c.activeCooldownError(scope, repo, cred); err != nil {
				return nil, err
			}
			var backoff time.Duration
			if hasRetryAfter {
				if lastRetryAfter > maxRetryBackoff {
					return nil, lastErr
				}
				backoff = lastRetryAfter
			} else {
				backoff = time.Duration(1<<(attempt-1)) * 200 * time.Millisecond
			}
			if dl, ok := ctx.Deadline(); ok {
				if remaining := time.Until(dl); backoff >= remaining {
					if lastErr != nil {
						return nil, lastErr
					}
					return nil, &scmfetch.Error{Kind: scmfetch.KindTimeout, Provider: scm.Bitbucket, Repo: repo, CredKind: cred.Kind}
				}
			}
			status := 0
			if lastErr != nil {
				status = lastErr.Status
			}
			slog.WarnContext(ctx, "bitbucketfetch: retrying request after backoff",
				"repo", repo,
				"status", status,
				"retry_after", lastRetryAfterRaw,
				"backoff", backoff,
				"attempt", attempt,
				"max_attempts", c.maxRetries)
			select {
			case <-ctx.Done():
				if errors.Is(ctx.Err(), context.DeadlineExceeded) && lastErr != nil {
					return nil, lastErr
				}
				return nil, &scmfetch.Error{Kind: scmfetch.KindTimeout, Provider: scm.Bitbucket, Repo: repo, CredKind: cred.Kind}
			case <-time.After(backoff):
			}
		}

		resp, err := c.doer.Open(ctx, req)
		if err != nil {
			var fe *remotefetch.Error
			isRemoteFetchErr := errors.As(err, &fe)
			se := ClassifyRemoteFetchError(err, repo, cred, c.clock())
			if se.Kind == scmfetch.KindRateLimited {
				d := se.RetryAfter
				if d <= 0 {
					d = scmfetch.CooldownDefault
				}
				c.cooldown.Record(scope, d)
				return nil, se
			}
			lastErr = se
			lastRetryAfterRaw, lastRetryAfter, hasRetryAfter = "", 0, false
			if isRemoteFetchErr && fe.Reason == remotefetch.ReasonStatus {
				lastRetryAfterRaw, lastRetryAfter, hasRetryAfter = scmfetch.ParseRetryAfterHeader(fe.Header, c.clock())
			}
			if isRetryableError(se) && attempt+1 < attempts {
				continue
			}
			return nil, se
		}

		if resp.Status < 200 || resp.Status >= 300 || resp.Status == http.StatusNonAuthoritativeInfo {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorPeekBytes))
			_ = resp.Body.Close()
			se := ClassifyStatus(resp.Status, resp.Header, snippet, repo, cred, c.clock())
			if se.Kind == scmfetch.KindRateLimited {
				d := se.RetryAfter
				if d <= 0 {
					d = scmfetch.CooldownDefault
				}
				c.cooldown.Record(scope, d)
				return nil, se
			}
			lastErr = se
			lastRetryAfterRaw, lastRetryAfter, hasRetryAfter = scmfetch.ParseRetryAfterHeader(resp.Header, c.clock())
			if isRetryableError(se) && attempt+1 < attempts {
				continue
			}
			return nil, se
		}

		c.cooldown.ClearIfElapsed(scope)
		return resp, nil
	}
	return nil, lastErr
}

func isRetryableError(e *scmfetch.Error) bool {
	if e == nil {
		return false
	}
	if e.Transient {
		return true
	}
	if e.Kind == scmfetch.KindUpstream && e.Status >= 500 && e.Status <= 599 {
		return true
	}
	return false
}

type writeErrTracker struct {
	w   io.Writer
	err error
}

func (t *writeErrTracker) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if err != nil {
		t.err = err
	}
	return n, err
}

func escapePathSegments(p string) string {
	segs := strings.Split(strings.Trim(p, "/"), "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

func escapeBitbucketQueryValue(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

func validateNextURL(raw string, expectedBase *url.URL) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil {
		return "", errors.New("invalid next link")
	}
	if !strings.EqualFold(u.Scheme, expectedBase.Scheme) {
		return "", errors.New("scheme mismatch in next link")
	}
	if !strings.EqualFold(u.Host, expectedBase.Host) {
		return "", errors.New("host mismatch in next link")
	}
	if u.Path != expectedBase.Path {
		return "", errors.New("path mismatch in next link")
	}
	return u.String(), nil
}

func snapshotRootEntries(dst *os.Root) map[string]struct{} {
	if dst == nil {
		return nil
	}
	f, err := rootopen.OpenDir(dst, ".")
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil
	}
	out := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		out[e.Name()] = struct{}{}
	}
	return out
}

func cleanupNewRootEntries(dst *os.Root, preExisting map[string]struct{}) {
	if dst == nil || preExisting == nil {
		return
	}
	f, err := rootopen.OpenDir(dst, ".")
	if err != nil {
		return
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return
	}
	for _, e := range entries {
		if _, existed := preExisting[e.Name()]; existed {
			continue
		}
		_ = dst.RemoveAll(e.Name())
	}
}
