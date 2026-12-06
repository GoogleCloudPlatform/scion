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

package adofetch

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // git blob object IDs are SHA-1
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

const (
	maxAPIResponseBytes = 4 << 20 // 4 MiB cap per JSON API response
	maxErrorPeekBytes   = 4 << 10 // 4 KiB cap for non-2xx / HTML error sniffing
	maxRetryBackoff     = 30 * time.Second
)

var _ scmfetch.Fetcher = (*Client)(nil)

// Options configures an Azure DevOps Client.
type Options struct {
	Endpoint Endpoint
	Doer     scmfetch.Doer
	Cooldown *scmfetch.Cooldown
	Clock    func() time.Time
	// MaxRetries caps transient 5xx and network retries per HTTP call (0 means
	// no retries; negative values are treated as 0).
	MaxRetries int
}

// Client resolves refs, lists trees, and fetches files and folders from Azure
// DevOps Git repositories.
type Client struct {
	endpoint   Endpoint
	doer       scmfetch.Doer
	cooldown   *scmfetch.Cooldown
	clock      func() time.Time
	maxRetries int
}

// defaultCooldown is the package-level Azure DevOps rate-limit cooldown tracker
// used when Options.Cooldown is nil, kept separate from scmfetch.SharedCooldown()
// so Azure DevOps rate limits never throttle other providers.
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
		endpoint:   ep,
		doer:       opts.Doer,
		cooldown:   cd,
		clock:      clk,
		maxRetries: retries,
	}
}

// Endpoint returns the client's effective Endpoint.
func (c *Client) Endpoint() Endpoint { return c.endpoint }

// Doer returns the underlying HTTP Doer configured on this client.
func (c *Client) Doer() scmfetch.Doer { return c.doer }

// Provider returns scm.AzureDevOps.
func (c *Client) Provider() scm.Provider { return scm.AzureDevOps }

// AllowedHosts returns the fixed list of exact hostnames this client may contact.
func (c *Client) AllowedHosts() []string { return c.endpoint.AllowedHosts() }

// ParseWebURL parses an Azure DevOps web URL against this client's WebHost.
func (c *Client) ParseWebURL(raw string) (scmfetch.Source, error) {
	return parseWebURLForHost(raw, c.endpoint.WebHost)
}

func validateSource(s scmfetch.Source) (string, error) {
	if s.Repo.Provider != "" && s.Repo.Provider != scm.AzureDevOps {
		return "", &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "source is not an Azure DevOps repository"}
	}
	if len(s.Repo.Path) != 3 {
		return "", &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "missing organization, project, or repository"}
	}
	for _, seg := range s.Repo.Path {
		if seg == "" {
			return "", &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Hint: "empty repository path segment"}
		}
	}
	return s.Repo.Path.String(), nil
}

// ResolveRef resolves s to a verified 40-hex commit SHA:
//   - Empty ref: queries repository metadata for defaultBranch, then resolves
//     that branch via refs?filter=heads/<branch>.
//   - Full 40-hex SHA: verified against commits/{sha}.
//   - Fully qualified branch ("refs/heads/<branch>", from ParseWebURL version=GB):
//     queries only refs?filter=heads/<branch> (exact match, no tag fallback).
//   - Fully qualified tag ("refs/tags/<tag>", from ParseWebURL version=GT):
//     queries only refs?filter=tags/<tag>&peelTags=true (exact match, using
//     peeledObjectId for annotated tags, no branch fallback).
//   - Bare ref (non-URL callers): queries refs?filter=heads/<ref> first, then
//     refs?filter=tags/<ref>&peelTags=true.
func (c *Client) ResolveRef(ctx context.Context, s scmfetch.Source, cred scmfetch.Credential) (scmfetch.ResolvedRef, scmfetch.Source, error) {
	repoSlug, err := validateSource(s)
	if err != nil {
		return scmfetch.ResolvedRef{}, s, err
	}

	if s.Ref == "" {
		defBranch, err := c.fetchDefaultBranch(ctx, s, repoSlug, cred)
		if err != nil {
			return scmfetch.ResolvedRef{}, s, err
		}
		sha, found, err := c.lookupRef(ctx, s, repoSlug, "heads/", defBranch, false, cred)
		if err != nil {
			return scmfetch.ResolvedRef{}, s, err
		}
		if !found {
			return scmfetch.ResolvedRef{}, s, &scmfetch.Error{
				Kind:     scmfetch.KindNotFound,
				Provider: scm.AzureDevOps,
				Status:   http.StatusNotFound,
				Repo:     repoSlug,
				CredKind: cred.Kind,
				Hint:     "default branch ref not found",
			}
		}
		resolved := s
		resolved.Ref = defBranch
		return scmfetch.ResolvedRef{
			CommitSHA: sha,
			Ref:       defBranch,
			Kind:      scmfetch.RefDefault,
		}, resolved, nil
	}

	if branch, ok := strings.CutPrefix(s.Ref, "refs/heads/"); ok {
		if !validRefName(branch) {
			return scmfetch.ResolvedRef{}, s, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Repo: repoSlug, Hint: "invalid branch ref"}
		}
		sha, found, err := c.lookupRef(ctx, s, repoSlug, "heads/", branch, false, cred)
		if err != nil {
			return scmfetch.ResolvedRef{}, s, err
		}
		if !found {
			return scmfetch.ResolvedRef{}, s, &scmfetch.Error{
				Kind:     scmfetch.KindNotFound,
				Provider: scm.AzureDevOps,
				Status:   http.StatusNotFound,
				Repo:     repoSlug,
				CredKind: cred.Kind,
				Hint:     cred.Hint,
			}
		}
		resolved := s
		resolved.Ref = branch
		return scmfetch.ResolvedRef{
			CommitSHA: sha,
			Ref:       branch,
			Kind:      scmfetch.RefBranch,
		}, resolved, nil
	}

	if tag, ok := strings.CutPrefix(s.Ref, "refs/tags/"); ok {
		if !validRefName(tag) {
			return scmfetch.ResolvedRef{}, s, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Repo: repoSlug, Hint: "invalid tag ref"}
		}
		sha, found, err := c.lookupRef(ctx, s, repoSlug, "tags/", tag, true, cred)
		if err != nil {
			return scmfetch.ResolvedRef{}, s, err
		}
		if !found {
			return scmfetch.ResolvedRef{}, s, &scmfetch.Error{
				Kind:     scmfetch.KindNotFound,
				Provider: scm.AzureDevOps,
				Status:   http.StatusNotFound,
				Repo:     repoSlug,
				CredKind: cred.Kind,
				Hint:     cred.Hint,
			}
		}
		resolved := s
		resolved.Ref = tag
		return scmfetch.ResolvedRef{
			CommitSHA: sha,
			Ref:       tag,
			Kind:      scmfetch.RefTag,
		}, resolved, nil
	}

	if scmfetch.IsFullCommitSHA(strings.ToLower(s.Ref)) {
		wantSHA := strings.ToLower(s.Ref)
		res, err := c.verifyCommitSHA(ctx, s, repoSlug, wantSHA, cred)
		if err != nil {
			return scmfetch.ResolvedRef{}, s, err
		}
		resolved := s
		resolved.Ref = wantSHA
		return res, resolved, nil
	}

	if sha, found, err := c.lookupRef(ctx, s, repoSlug, "heads/", s.Ref, false, cred); err != nil {
		return scmfetch.ResolvedRef{}, s, err
	} else if found {
		return scmfetch.ResolvedRef{
			CommitSHA: sha,
			Ref:       s.Ref,
			Kind:      scmfetch.RefBranch,
		}, s, nil
	}

	if sha, found, err := c.lookupRef(ctx, s, repoSlug, "tags/", s.Ref, true, cred); err != nil {
		return scmfetch.ResolvedRef{}, s, err
	} else if found {
		return scmfetch.ResolvedRef{
			CommitSHA: sha,
			Ref:       s.Ref,
			Kind:      scmfetch.RefTag,
		}, s, nil
	}

	return scmfetch.ResolvedRef{}, s, &scmfetch.Error{
		Kind:     scmfetch.KindNotFound,
		Provider: scm.AzureDevOps,
		Status:   http.StatusNotFound,
		Repo:     repoSlug,
		CredKind: cred.Kind,
		Hint:     cred.Hint,
	}
}

func (c *Client) fetchDefaultBranch(ctx context.Context, s scmfetch.Source, repoSlug string, cred scmfetch.Credential) (string, error) {
	q := url.Values{}
	q.Set("api-version", apiVersion)
	u := c.endpoint.repoAPIURL(s.Repo) + "?" + q.Encode()
	body, err := c.doJSON(ctx, u, repoSlug, cred, 1<<20)
	if err != nil {
		return "", err
	}
	var meta struct {
		DefaultBranch string `json:"defaultBranch"`
	}
	if err := json.Unmarshal(body, &meta); err != nil {
		return "", &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.AzureDevOps, Repo: repoSlug, Hint: "invalid repository metadata response", Err: err}
	}
	branch := strings.TrimSpace(meta.DefaultBranch)
	branch = strings.TrimPrefix(branch, "refs/heads/")
	if branch == "" {
		return "", &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.AzureDevOps, Repo: repoSlug, Hint: "repository metadata missing defaultBranch"}
	}
	return branch, nil
}

func (c *Client) verifyCommitSHA(ctx context.Context, s scmfetch.Source, repoSlug, wantSHA string, cred scmfetch.Credential) (scmfetch.ResolvedRef, error) {
	q := url.Values{}
	q.Set("api-version", apiVersion)
	u := c.endpoint.repoAPIURL(s.Repo) + "/commits/" + url.PathEscape(wantSHA) + "?" + q.Encode()
	body, err := c.doJSON(ctx, u, repoSlug, cred, 1<<20)
	if err != nil {
		return scmfetch.ResolvedRef{}, err
	}
	var commit struct {
		CommitID string `json:"commitId"`
	}
	if err := json.Unmarshal(body, &commit); err != nil {
		return scmfetch.ResolvedRef{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.AzureDevOps, Repo: repoSlug, Hint: "invalid commit response", Err: err}
	}
	sha := strings.ToLower(strings.TrimSpace(commit.CommitID))
	if !scmfetch.IsFullCommitSHA(sha) {
		return scmfetch.ResolvedRef{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.AzureDevOps, Repo: repoSlug, Hint: "invalid commit SHA in response"}
	}
	if sha != wantSHA {
		return scmfetch.ResolvedRef{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.AzureDevOps, Repo: repoSlug, Hint: "resolved commit SHA does not match requested SHA"}
	}
	return scmfetch.ResolvedRef{
		CommitSHA: sha,
		Ref:       wantSHA,
		Kind:      scmfetch.RefSHA,
	}, nil
}

type adoRefList struct {
	Value []adoRefEntry `json:"value"`
}

type adoRefEntry struct {
	Name           string `json:"name"`
	ObjectID       string `json:"objectId"`
	PeeledObjectID string `json:"peeledObjectId"`
}

func (c *Client) lookupRef(ctx context.Context, s scmfetch.Source, repoSlug, prefix, ref string, peelTags bool, cred scmfetch.Credential) (string, bool, error) {
	q := url.Values{}
	q.Set("filter", prefix+ref)
	if peelTags {
		q.Set("peelTags", "true")
	}
	q.Set("api-version", apiVersion)
	u := c.endpoint.repoAPIURL(s.Repo) + "/refs?" + q.Encode()
	body, err := c.doJSON(ctx, u, repoSlug, cred, maxAPIResponseBytes)
	if err != nil {
		return "", false, err
	}
	var list adoRefList
	if err := json.Unmarshal(body, &list); err != nil {
		return "", false, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.AzureDevOps, Repo: repoSlug, Hint: "invalid refs response", Err: err}
	}
	wantName := "refs/" + prefix + ref
	for _, e := range list.Value {
		if e.Name != wantName {
			continue
		}
		sha := strings.ToLower(strings.TrimSpace(e.ObjectID))
		if peelTags && strings.TrimSpace(e.PeeledObjectID) != "" {
			sha = strings.ToLower(strings.TrimSpace(e.PeeledObjectID))
		}
		if !scmfetch.IsFullCommitSHA(sha) {
			return "", false, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.AzureDevOps, Repo: repoSlug, Hint: "invalid commit SHA in ref response"}
		}
		return sha, true, nil
	}
	return "", false, nil
}

type adoItemList struct {
	Count int            `json:"count"`
	Value []adoItemEntry `json:"value"`
}

type adoItemEntry struct {
	ObjectID      string `json:"objectId"`
	GitObjectType string `json:"gitObjectType"`
	CommitID      string `json:"commitId"`
	Path          string `json:"path"`
	IsFolder      bool   `json:"isFolder"`
	IsSymLink     bool   `json:"isSymLink"`
	Size          *int64 `json:"size,omitempty"`
}

// ListTree lists the recursive repository tree for s.Path at commitSHA via
// items?scopePath=&recursionLevel=Full&versionDescriptor... .
// File.BlobSHA is populated from each blob's objectId and File.Size is set to
// the returned size when present or -1 otherwise.
func (c *Client) ListTree(ctx context.Context, s scmfetch.Source, commitSHA string, cred scmfetch.Credential, l scmfetch.Limits) (scmfetch.Tree, error) {
	tree, _, err := c.listTreeWithSymlinks(ctx, s, commitSHA, cred, l)
	return tree, err
}

func (c *Client) listTreeWithSymlinks(ctx context.Context, s scmfetch.Source, commitSHA string, cred scmfetch.Credential, l scmfetch.Limits) (scmfetch.Tree, map[string]struct{}, error) {
	repoSlug, err := validateSource(s)
	if err != nil {
		return scmfetch.Tree{}, nil, err
	}
	if !scmfetch.IsFullCommitSHA(commitSHA) {
		return scmfetch.Tree{}, nil, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Repo: repoSlug, Hint: "commit SHA must be a full 40-character lowercase hex SHA"}
	}
	l = l.WithDefaults()

	subPath := strings.Trim(s.Path, "/")
	scopePath := "/"
	if subPath != "" {
		scopePath = "/" + subPath
	}

	q := url.Values{}
	q.Set("scopePath", scopePath)
	q.Set("recursionLevel", "Full")
	q.Set("versionDescriptor.version", commitSHA)
	q.Set("versionDescriptor.versionType", "commit")
	q.Set("api-version", apiVersion)
	u := c.endpoint.repoAPIURL(s.Repo) + "/items?" + q.Encode()

	body, err := c.doJSON(ctx, u, repoSlug, cred, maxAPIResponseBytes)
	if err != nil {
		return scmfetch.Tree{}, nil, err
	}
	var list adoItemList
	if err := json.Unmarshal(body, &list); err != nil {
		return scmfetch.Tree{}, nil, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.AzureDevOps, Repo: repoSlug, Hint: "invalid items response", Err: err}
	}

	var (
		treeSHA      string
		files        []scmfetch.File
		symlinkPaths map[string]struct{}
		totalKnown   int64
		matchedAny   bool
	)
	for _, item := range list.Value {
		rawRel := strings.Trim(item.Path, "/")
		var rel string
		if subPath != "" {
			if rawRel == subPath {
				matchedAny = true
				if (item.GitObjectType == "tree" || item.IsFolder) && scmfetch.IsFullCommitSHA(strings.ToLower(strings.TrimSpace(item.ObjectID))) {
					treeSHA = strings.ToLower(strings.TrimSpace(item.ObjectID))
				}
				continue
			}
			if !strings.HasPrefix(rawRel, subPath+"/") {
				continue
			}
			rel = strings.TrimPrefix(rawRel, subPath+"/")
			matchedAny = true
		} else {
			if rawRel == "" {
				matchedAny = true
				if (item.GitObjectType == "tree" || item.IsFolder) && scmfetch.IsFullCommitSHA(strings.ToLower(strings.TrimSpace(item.ObjectID))) {
					treeSHA = strings.ToLower(strings.TrimSpace(item.ObjectID))
				}
				continue
			}
			rel = rawRel
			matchedAny = true
		}

		if !scmfetch.ValidRelativePath(rel) {
			return scmfetch.Tree{}, nil, &scmfetch.Error{Kind: scmfetch.KindUnsupportedContent, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "unsafe path in repository tree"}
		}
		if scmfetch.HasDotGitSegment(rel) {
			continue
		}

		if item.IsSymLink {
			if l.OnSymlink == scmfetch.PolicyReject {
				return scmfetch.Tree{}, nil, &scmfetch.Error{Kind: scmfetch.KindUnsupportedContent, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "repository contains a symlink"}
			}
			if symlinkPaths == nil {
				symlinkPaths = make(map[string]struct{})
			}
			symlinkPaths[rel] = struct{}{}
			continue
		}

		switch strings.ToLower(item.GitObjectType) {
		case "tree":
			continue
		case "commit":
			if l.OnSubmodule == scmfetch.PolicyReject {
				return scmfetch.Tree{}, nil, &scmfetch.Error{Kind: scmfetch.KindUnsupportedContent, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "repository contains a submodule"}
			}
			continue
		case "blob":
			if item.IsFolder {
				continue
			}
		default:
			continue
		}

		if l.MaxNameBytes > 0 && len(rel) > l.MaxNameBytes {
			return scmfetch.Tree{}, nil, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "file path exceeds maximum name length"}
		}

		size := int64(-1)
		if item.Size != nil && *item.Size >= 0 {
			size = *item.Size
			if l.MaxFileBytes > 0 && size > l.MaxFileBytes {
				return scmfetch.Tree{}, nil, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "file exceeds maximum file size"}
			}
			totalKnown += size
			if l.MaxTotal > 0 && totalKnown > l.MaxTotal {
				return scmfetch.Tree{}, nil, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "directory exceeds maximum total size"}
			}
		}

		files = append(files, scmfetch.File{
			Path:    rel,
			Mode:    0o644,
			Size:    size,
			BlobSHA: strings.ToLower(strings.TrimSpace(item.ObjectID)),
		})
		if l.MaxFiles > 0 && len(files) > l.MaxFiles {
			return scmfetch.Tree{}, nil, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "directory exceeds maximum file count"}
		}
	}

	if subPath != "" && !matchedAny {
		return scmfetch.Tree{}, nil, &scmfetch.Error{
			Kind:     scmfetch.KindNotFound,
			Provider: scm.AzureDevOps,
			Status:   http.StatusNotFound,
			Repo:     repoSlug,
			CredKind: cred.Kind,
			Hint:     "source folder not found at commit",
		}
	}

	return scmfetch.Tree{
		TreeSHA: treeSHA,
		Files:   files,
	}, symlinkPaths, nil
}

// FetchFile downloads a single raw file via blobs/{objectId}?$format=octetstream
// (when f.BlobSHA is a valid 40-hex SHA) or items?path=...&$format=octetstream
// at commitSHA, enforcing a mid-stream byte cap and verifying the git blob
// SHA-1 when f.BlobSHA is set.
func (c *Client) FetchFile(ctx context.Context, s scmfetch.Source, commitSHA string, f scmfetch.File, cred scmfetch.Credential, w io.Writer) error {
	repoSlug, err := validateSource(s)
	if err != nil {
		return err
	}
	if !scmfetch.IsFullCommitSHA(commitSHA) {
		return &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.AzureDevOps, Repo: repoSlug, Hint: "commit SHA must be a full 40-character lowercase hex SHA"}
	}
	if !scmfetch.ValidRelativePath(f.Path) {
		return &scmfetch.Error{Kind: scmfetch.KindUnsupportedContent, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "unsafe file path"}
	}

	byteCap := int64(scmfetch.DefaultFetchFileMaxBytes)
	expectExactSize := f.Size > 0 || (f.Size == 0 && f.BlobSHA != "")
	if f.Size >= 0 && expectExactSize {
		byteCap = f.Size
	}
	reqMaxBytes := byteCap
	if reqMaxBytes <= 0 {
		reqMaxBytes = 1
	}

	var u string
	blobSHA := strings.ToLower(strings.TrimSpace(f.BlobSHA))
	if scmfetch.IsFullCommitSHA(blobSHA) {
		q := url.Values{}
		q.Set("$format", "octetstream")
		q.Set("api-version", apiVersion)
		u = c.endpoint.repoAPIURL(s.Repo) + "/blobs/" + url.PathEscape(blobSHA) + "?" + q.Encode()
	} else {
		fullPath := strings.Trim(f.Path, "/")
		if sub := strings.Trim(s.Path, "/"); sub != "" {
			fullPath = sub + "/" + fullPath
		}
		q := url.Values{}
		q.Set("path", "/"+fullPath)
		q.Set("versionDescriptor.version", commitSHA)
		q.Set("versionDescriptor.versionType", "commit")
		q.Set("$format", "octetstream")
		q.Set("api-version", apiVersion)
		u = c.endpoint.repoAPIURL(s.Repo) + "/items?" + q.Encode()
	}

	hdr := http.Header{"Accept": {"application/octet-stream"}}
	resp, err := c.doAPI(ctx, scmfetch.Request{URL: u, Header: hdr, MaxBytes: reqMaxBytes}, repoSlug, cred)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if isHTMLResponse(resp.Header, nil) {
		return ClassifyStatus(resp.Status, resp.Header, nil, repoSlug, cred, c.clock())
	}

	capR := &scmfetch.StreamCapReader{R: resp.Body, Remaining: byteCap}

	// When Size is unknown (< 0) and BlobSHA is present, buffer within byteCap
	// so we can compute "blob <n>\0" + bytes and verify the git blob SHA-1
	// before writing to w.
	if f.Size < 0 && blobSHA != "" {
		var buf bytes.Buffer
		if _, copyErr := io.Copy(&buf, capR); copyErr != nil {
			if errors.Is(copyErr, scmfetch.ErrStreamTooLarge) {
				return &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "raw file exceeds size limit"}
			}
			return ClassifyRemoteFetchError(copyErr, repoSlug, cred, c.clock())
		}
		gotSHA := computeGitBlobSHA(buf.Bytes())
		if !strings.EqualFold(gotSHA, blobSHA) {
			return &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "raw file blob SHA mismatch"}
		}
		if _, err := w.Write(buf.Bytes()); err != nil {
			return err
		}
		return nil
	}

	wt := &writeErrTracker{w: w}
	var dst io.Writer = wt
	var blobHash interface{ Sum([]byte) []byte }
	if blobSHA != "" && f.Size >= 0 {
		sh := sha1.New() //nolint:gosec // git blob object IDs are SHA-1
		_, _ = fmt.Fprintf(sh, "blob %d\x00", f.Size)
		blobHash = sh
		dst = io.MultiWriter(wt, sh)
	}

	n, copyErr := io.Copy(dst, capR)
	if copyErr != nil {
		if wt.err != nil {
			return wt.err
		}
		if errors.Is(copyErr, scmfetch.ErrStreamTooLarge) {
			return &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "raw file exceeds size limit"}
		}
		return ClassifyRemoteFetchError(copyErr, repoSlug, cred, c.clock())
	}
	if expectExactSize && n != f.Size {
		return &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "raw file size does not match git tree"}
	}
	if blobHash != nil {
		gotSHA := hex.EncodeToString(blobHash.Sum(nil))
		if !strings.EqualFold(gotSHA, blobSHA) {
			return &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "raw file blob SHA mismatch"}
		}
	}
	return nil
}

// FetchFolder resolves s, lists its tree, downloads the folder zip at the
// resolved commit SHA via items?scopePath=...&$format=zip&versionDescriptor...,
// and extracts it exclusively via scmfetch.ExtractZip into dst (*os.Root) with
// git blob SHA-1 verification and mid-stream size/ratio limits.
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

	tree, symlinkPaths, err := c.listTreeWithSymlinks(ctx, resolvedSrc, resolved.CommitSHA, cred, l)
	if err != nil {
		return scmfetch.FolderResult{}, err
	}

	repoSlug, err := validateSource(resolvedSrc)
	if err != nil {
		return scmfetch.FolderResult{}, err
	}

	if l.MaxDownload <= 0 || l.MaxUnpacked <= 0 {
		return scmfetch.FolderResult{}, &scmfetch.Error{
			Kind:     scmfetch.KindTooLarge,
			Provider: scm.AzureDevOps,
			Repo:     repoSlug,
			CredKind: cred.Kind,
			Hint:     "zip fetch requires positive MaxDownload and MaxUnpacked limits",
		}
	}

	subPath := strings.Trim(resolvedSrc.Path, "/")
	scopePath := "/"
	if subPath != "" {
		scopePath = "/" + subPath
	}

	q := url.Values{}
	q.Set("scopePath", scopePath)
	q.Set("$format", "zip")
	q.Set("versionDescriptor.version", resolved.CommitSHA)
	q.Set("versionDescriptor.versionType", "commit")
	q.Set("api-version", apiVersion)
	u := c.endpoint.repoAPIURL(resolvedSrc.Repo) + "/items?" + q.Encode()

	hdr := http.Header{"Accept": {"application/zip"}}
	resp, err := c.doAPI(ctx, scmfetch.Request{URL: u, Header: hdr, MaxBytes: l.MaxDownload}, repoSlug, cred)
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
		TooLargeErr: &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.AzureDevOps, Repo: repoSlug, CredKind: cred.Kind, Hint: "archive download exceeds MaxDownload"},
	}

	// Peek initial bytes to catch HTML sign-in pages even if Content-Type was omitted.
	br := bufio.NewReaderSize(body, 64)
	peek, _ := br.Peek(20)
	if isHTMLResponse(resp.Header, peek) {
		return scmfetch.FolderResult{}, ClassifyStatus(resp.Status, resp.Header, peek, repoSlug, cred, c.clock())
	}

	// Live Azure DevOps items?$format=zip returns flat entries at zip root for
	// scopePath=/ and entries prefixed with path.Base(subPath)+"/" for any
	// non-root scopePath. ADO zips do not support export-ignore, so every
	// non-symlink file in the listing must be present in the archive.
	expectedTopDir := ""
	if subPath != "" {
		expectedTopDir = path.Base(subPath)
	}
	res, err := scmfetch.ExtractZip(br, dst, scmfetch.ZipExtractOptions{
		Provider:            scm.AzureDevOps,
		Repo:                repoSlug,
		StripTopDir:         subPath != "",
		ExpectedTopDir:      expectedTopDir,
		Tree:                &tree,
		RequireAllTreeFiles: true,
		SkipSymlinkPaths:    symlinkPaths,
		Limits:              l,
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
		Skipped:   res.Skipped,
		Strategy:  scmfetch.StrategyZip,
	}, nil
}

func (c *Client) doJSON(ctx context.Context, rawURL, repo string, cred scmfetch.Credential, maxBytes int64) ([]byte, error) {
	hdr := http.Header{"Accept": {"application/json"}}
	resp, err := c.doAPI(ctx, scmfetch.Request{URL: rawURL, Header: hdr, MaxBytes: maxBytes}, repo, cred)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if readErr != nil {
		return nil, ClassifyRemoteFetchError(readErr, repo, cred, c.clock())
	}
	if int64(len(body)) > maxBytes {
		return nil, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.AzureDevOps, Repo: repo, CredKind: cred.Kind, Hint: "API response exceeds limit"}
	}
	if isHTMLResponse(resp.Header, body) {
		return nil, ClassifyStatus(resp.Status, resp.Header, body, repo, cred, c.clock())
	}
	return body, nil
}

func (c *Client) doAPI(ctx context.Context, req scmfetch.Request, repo string, cred scmfetch.Credential) (*scmfetch.Response, error) {
	if !cred.IsAnonymous() {
		req.Authorization = scm.AzureDevOps.APIAuth(cred.Token)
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
		Provider:   scm.AzureDevOps,
		Status:     http.StatusTooManyRequests,
		RetryAfter: ra,
		Repo:       repo,
		CredKind:   cred.Kind,
		Hint:       cred.Hint,
	}
}

func (c *Client) do(ctx context.Context, req scmfetch.Request, repo string, cred scmfetch.Credential) (*scmfetch.Response, error) {
	if c.doer == nil {
		return nil, &scmfetch.Error{Kind: scmfetch.KindUnreachable, Provider: scm.AzureDevOps, Repo: repo, Hint: "no HTTP transport configured"}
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
					return nil, &scmfetch.Error{Kind: scmfetch.KindTimeout, Provider: scm.AzureDevOps, Repo: repo, CredKind: cred.Kind}
				}
			}
			status := 0
			if lastErr != nil {
				status = lastErr.Status
			}
			slog.WarnContext(ctx, "adofetch: retrying request after backoff",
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
				return nil, &scmfetch.Error{Kind: scmfetch.KindTimeout, Provider: scm.AzureDevOps, Repo: repo, CredKind: cred.Kind}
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

func computeGitBlobSHA(content []byte) string {
	h := sha1.New() //nolint:gosec // git blob object IDs are SHA-1
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(content))
	_, _ = h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}
