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

package gitlabfetch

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
	defaultTreePerPage   = 100
	defaultSearchPerPage = 100
)

var _ scmfetch.Fetcher = (*Client)(nil)

// Options configures a GitLab Client.
type Options struct {
	Endpoint Endpoint
	Doer     scmfetch.Doer
	Cooldown *scmfetch.Cooldown
	Clock    func() time.Time
	// MaxRetries caps transient 5xx and network retries per HTTP call (0 means
	// no retries; negative values are treated as 0).
	MaxRetries int
}

// Client resolves refs, lists trees, and fetches files and folders from GitLab.
type Client struct {
	endpoint   Endpoint
	doer       scmfetch.Doer
	cooldown   *scmfetch.Cooldown
	clock      func() time.Time
	maxRetries int
}

// defaultCooldown is the package-level GitLab rate-limit cooldown tracker used
// when Options.Cooldown is nil, kept separate from scmfetch.SharedCooldown() so
// GitLab rate limits never throttle GitHub fetches (and vice versa).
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

// Provider returns scm.GitLab.
func (c *Client) Provider() scm.Provider { return scm.GitLab }

// AllowedHosts returns the fixed list of exact hostnames this client may contact.
func (c *Client) AllowedHosts() []string { return c.endpoint.AllowedHosts() }

// ParseWebURL parses a GitLab web URL against this client's WebHost.
func (c *Client) ParseWebURL(raw string) (scmfetch.Source, error) {
	return parseWebURLForHost(raw, c.endpoint.WebHost)
}

func validateSource(s scmfetch.Source) (string, error) {
	if s.Repo.Provider != "" && s.Repo.Provider != scm.GitLab {
		return "", &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.GitLab, Hint: "source is not a GitLab repository"}
	}
	if len(s.Repo.Path) < 2 {
		return "", &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.GitLab, Hint: "missing group or project"}
	}
	for _, seg := range s.Repo.Path {
		if seg == "" {
			return "", &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.GitLab, Hint: "empty repository path segment"}
		}
	}
	return s.Repo.Path.String(), nil
}

// ResolveRef resolves s to a verified 40-hex commit SHA and returns the
// disambiguated Source (with Ref and Path finalized and RefAmbiguous cleared).
//
//   - Ambiguous /-/tree/<rest> or /-/blob/<rest>: queries repository/branches?search=
//     then repository/tags?search= and picks the longest matching segment prefix.
//   - Empty ref: queries /api/v4/projects/{id} for default_branch, then resolves
//     it via repository/commits/{default_branch}.
//   - Full 40-hex SHA: verified against repository/commits/{sha} (passthrough
//     only after server verification).
//   - Unambiguous ref: queries repository/commits/{url.PathEscape(ref)}.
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
		res, err := c.resolveCommitSHA(ctx, resolved, repoSlug, matched, kind, cred)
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
		res, err := c.resolveCommitSHA(ctx, resolved, repoSlug, defBranch, scmfetch.RefDefault, cred)
		if err != nil {
			return scmfetch.ResolvedRef{}, s, err
		}
		return res, resolved, nil
	}

	kind := scmfetch.RefBranch
	if scmfetch.IsFullCommitSHA(s.Ref) {
		kind = scmfetch.RefSHA
	}
	res, err := c.resolveCommitSHA(ctx, s, repoSlug, s.Ref, kind, cred)
	if err != nil {
		return scmfetch.ResolvedRef{}, s, err
	}
	return res, s, nil
}

func (c *Client) fetchDefaultBranch(ctx context.Context, s scmfetch.Source, repoSlug string, cred scmfetch.Credential) (string, error) {
	u := c.endpoint.projectAPIURL(s.Repo)
	body, err := c.doJSON(ctx, u, repoSlug, cred, 1<<20)
	if err != nil {
		return "", err
	}
	var meta struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(body, &meta); err != nil {
		return "", &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.GitLab, Repo: repoSlug, Hint: "invalid project metadata response", Err: err}
	}
	if meta.DefaultBranch == "" {
		return "", &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.GitLab, Repo: repoSlug, Hint: "project metadata missing default_branch"}
	}
	return meta.DefaultBranch, nil
}

func (c *Client) resolveCommitSHA(ctx context.Context, s scmfetch.Source, repoSlug, ref string, kind scmfetch.RefKind, cred scmfetch.Credential) (scmfetch.ResolvedRef, error) {
	u := c.endpoint.projectAPIURL(s.Repo) + "/repository/commits/" + url.PathEscape(ref)
	body, err := c.doJSON(ctx, u, repoSlug, cred, 1<<20)
	if err != nil {
		return scmfetch.ResolvedRef{}, err
	}
	var commit struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &commit); err != nil {
		return scmfetch.ResolvedRef{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.GitLab, Repo: repoSlug, Hint: "invalid commit response", Err: err}
	}
	sha := strings.ToLower(strings.TrimSpace(commit.ID))
	if !scmfetch.IsFullCommitSHA(sha) {
		return scmfetch.ResolvedRef{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.GitLab, Repo: repoSlug, Hint: "invalid commit SHA in response"}
	}
	if kind == scmfetch.RefSHA && sha != strings.ToLower(ref) {
		return scmfetch.ResolvedRef{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.GitLab, Repo: repoSlug, Hint: "resolved commit SHA does not match requested SHA"}
	}
	return scmfetch.ResolvedRef{
		CommitSHA: sha,
		Ref:       ref,
		Kind:      kind,
	}, nil
}

type gitlabRefEntry struct {
	Name   string `json:"name"`
	Commit struct {
		ID string `json:"id"`
	} `json:"commit"`
}

func (c *Client) disambiguateRef(ctx context.Context, s scmfetch.Source, repoSlug string, cred scmfetch.Credential) (refName, sha string, kind scmfetch.RefKind, pathRest []string, err error) {
	firstSeg := s.RefAmbiguous[0]

	// Try branches first (matches git ls-remote --heads precedence), then tags.
	for _, ns := range []struct {
		endpoint string
		kind     scmfetch.RefKind
	}{
		{"/repository/branches", scmfetch.RefBranch},
		{"/repository/tags", scmfetch.RefTag},
	} {
		bestSegs := 0
		page := 1
		for page <= maxRefSearchPages {
			u := c.endpoint.projectAPIURL(s.Repo) + ns.endpoint +
				"?search=" + url.QueryEscape("^"+firstSeg) +
				"&per_page=" + strconv.Itoa(defaultSearchPerPage) +
				"&page=" + strconv.Itoa(page)
			body, hdr, reqErr := c.doJSONWithHeader(ctx, u, repoSlug, cred, maxAPIResponseBytes)
			if reqErr != nil {
				var se *scmfetch.Error
				if errors.As(reqErr, &se) && se.Kind == scmfetch.KindNotFound {
					break
				}
				return "", "", "", nil, reqErr
			}
			var entries []gitlabRefEntry
			if decErr := json.Unmarshal(body, &entries); decErr != nil {
				return "", "", "", nil, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.GitLab, Repo: repoSlug, Hint: "invalid ref search response", Err: decErr}
			}
			for _, e := range entries {
				if e.Name == "" {
					continue
				}
				nameSegs := strings.Split(e.Name, "/")
				if len(nameSegs) > len(s.RefAmbiguous) || len(nameSegs) <= bestSegs {
					continue
				}
				if scmfetch.SegmentsMatchPrefix(s.RefAmbiguous, nameSegs) {
					bestSegs = len(nameSegs)
					refName = e.Name
					sha = strings.ToLower(strings.TrimSpace(e.Commit.ID))
					kind = ns.kind
					pathRest = s.RefAmbiguous[len(nameSegs):]
				}
			}
			nextPage := ""
			if hdr != nil {
				nextPage = strings.TrimSpace(hdr.Get("X-Next-Page"))
			}
			if nextPage == "" || len(entries) == 0 {
				break
			}
			nextNum, parseErr := strconv.Atoi(nextPage)
			if parseErr != nil || nextNum <= page {
				break
			}
			if nextNum > maxRefSearchPages {
				return "", "", "", nil, &scmfetch.Error{
					Kind:     scmfetch.KindTooLarge,
					Provider: scm.GitLab,
					Repo:     repoSlug,
					Hint:     "repository has too many matching refs to disambiguate",
				}
			}
			page = nextNum
		}
		if bestSegs > 0 {
			return refName, sha, kind, pathRest, nil
		}
	}

	return "", "", "", nil, &scmfetch.Error{
		Kind:     scmfetch.KindNotFound,
		Provider: scm.GitLab,
		Status:   http.StatusNotFound,
		Repo:     repoSlug,
		CredKind: cred.Kind,
		Hint:     cred.Hint,
	}
}

type gitlabTreeEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
	Path string `json:"path"`
	Mode string `json:"mode"`
}

// ListTree lists the recursive repository tree for s.Path at commitSHA using
// GitLab's keyset pagination. File.BlobSHA is populated from each blob's git
// object ID and File.Size is set to -1 (GitLab omits sizes from tree listings).
func (c *Client) ListTree(ctx context.Context, s scmfetch.Source, commitSHA string, cred scmfetch.Credential, l scmfetch.Limits) (scmfetch.Tree, error) {
	repoSlug, err := validateSource(s)
	if err != nil {
		return scmfetch.Tree{}, err
	}
	if !scmfetch.IsFullCommitSHA(commitSHA) {
		return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.GitLab, Repo: repoSlug, Hint: "commit SHA must be a full 40-character lowercase hex SHA"}
	}
	l = l.WithDefaults()

	subPath := strings.Trim(s.Path, "/")
	baseTreeURL := c.endpoint.projectAPIURL(s.Repo) + "/repository/tree"
	q := url.Values{}
	q.Set("ref", commitSHA)
	q.Set("recursive", "true")
	q.Set("pagination", "keyset")
	q.Set("per_page", strconv.Itoa(defaultTreePerPage))
	if subPath != "" {
		q.Set("path", subPath)
	}
	nextURL := baseTreeURL + "?" + q.Encode()

	baseParsed, err := url.Parse(baseTreeURL)
	if err != nil {
		return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.GitLab, Repo: repoSlug, Hint: "invalid endpoint URL"}
	}

	var files []scmfetch.File
	totalRawEntries := 0
	visited := make(map[string]struct{})

	for page := 0; nextURL != ""; page++ {
		if page >= maxTreePages {
			return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "repository tree pagination exceeds limit"}
		}
		if _, dup := visited[nextURL]; dup {
			return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "pagination loop detected"}
		}
		visited[nextURL] = struct{}{}

		body, hdr, reqErr := c.doJSONWithHeader(ctx, nextURL, repoSlug, cred, maxAPIResponseBytes)
		if reqErr != nil {
			return scmfetch.Tree{}, reqErr
		}
		var entries []gitlabTreeEntry
		if decErr := json.Unmarshal(body, &entries); decErr != nil {
			return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.GitLab, Repo: repoSlug, Hint: "invalid repository tree response", Err: decErr}
		}
		totalRawEntries += len(entries)

		for _, e := range entries {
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
				return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindUnsupportedContent, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "unsafe path in repository tree"}
			}
			if scmfetch.HasDotGitSegment(rel) {
				continue
			}

			switch e.Type {
			case "tree":
				continue
			case "commit":
				if l.OnSubmodule == scmfetch.PolicyReject {
					return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindUnsupportedContent, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "repository contains a submodule"}
				}
				continue
			case "blob":
				if e.Mode == "120000" {
					if l.OnSymlink == scmfetch.PolicyReject {
						return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindUnsupportedContent, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "repository contains a symlink"}
					}
					continue
				}
			default:
				continue
			}

			if l.MaxNameBytes > 0 && len(rel) > l.MaxNameBytes {
				return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "file path exceeds maximum name length"}
			}
			files = append(files, scmfetch.File{
				Path:    rel,
				Mode:    scmfetch.NormalizeGitMode(e.Mode),
				Size:    -1,
				BlobSHA: strings.ToLower(strings.TrimSpace(e.ID)),
			})
			if l.MaxFiles > 0 && len(files) > l.MaxFiles {
				return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "directory exceeds maximum file count"}
			}
		}

		nextLink := parseNextLink(hdr)
		if nextLink == "" {
			break
		}
		validated, valErr := validateNextTreeURL(nextLink, baseParsed)
		if valErr != nil {
			return scmfetch.Tree{}, &scmfetch.Error{Kind: scmfetch.KindUnreachable, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "invalid pagination link"}
		}
		nextURL = validated
	}

	if subPath != "" && totalRawEntries == 0 {
		return scmfetch.Tree{}, &scmfetch.Error{
			Kind:     scmfetch.KindNotFound,
			Provider: scm.GitLab,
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
// /api/v4/projects/{id}/repository/files/{path}/raw?ref={sha}, enforcing a
// mid-stream byte limit and verifying the git blob SHA-1 when f.BlobSHA is set.
func (c *Client) FetchFile(ctx context.Context, s scmfetch.Source, commitSHA string, f scmfetch.File, cred scmfetch.Credential, w io.Writer) error {
	repoSlug, err := validateSource(s)
	if err != nil {
		return err
	}
	if !scmfetch.IsFullCommitSHA(commitSHA) {
		return &scmfetch.Error{Kind: scmfetch.KindInvalidSource, Provider: scm.GitLab, Repo: repoSlug, Hint: "commit SHA must be a full 40-character lowercase hex SHA"}
	}
	if !scmfetch.ValidRelativePath(f.Path) {
		return &scmfetch.Error{Kind: scmfetch.KindUnsupportedContent, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "unsafe file path"}
	}

	fullPath := strings.Trim(f.Path, "/")
	if sub := strings.Trim(s.Path, "/"); sub != "" {
		fullPath = sub + "/" + fullPath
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

	u := c.endpoint.projectAPIURL(s.Repo) + "/repository/files/" + url.PathEscape(fullPath) +
		"/raw?ref=" + url.PathEscape(commitSHA)

	resp, err := c.doAPI(ctx, scmfetch.Request{URL: u, MaxBytes: reqMaxBytes}, repoSlug, cred)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	capR := &scmfetch.StreamCapReader{R: resp.Body, Remaining: byteCap}

	// When Size is unknown (< 0, the normal GitLab ListTree case) and BlobSHA is
	// present, buffer within byteCap so we can compute "blob <n>\0" + bytes and
	// verify the git blob SHA-1 before writing to w.
	if f.Size < 0 && f.BlobSHA != "" {
		var buf bytes.Buffer
		if _, copyErr := io.Copy(&buf, capR); copyErr != nil {
			if errors.Is(copyErr, scmfetch.ErrStreamTooLarge) {
				return &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "raw file exceeds size limit"}
			}
			return ClassifyRemoteFetchError(copyErr, repoSlug, cred, c.clock())
		}
		gotSHA := computeGitBlobSHA(buf.Bytes())
		if !strings.EqualFold(gotSHA, f.BlobSHA) {
			return &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "raw file blob SHA mismatch"}
		}
		if _, err := w.Write(buf.Bytes()); err != nil {
			return err
		}
		return nil
	}

	wt := &writeErrTracker{w: w}
	var dst io.Writer = wt
	var blobHash interface{ Sum([]byte) []byte }
	if f.BlobSHA != "" && f.Size >= 0 {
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
			return &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "raw file exceeds size limit"}
		}
		return ClassifyRemoteFetchError(copyErr, repoSlug, cred, c.clock())
	}
	if expectExactSize && n != f.Size {
		return &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "raw file size does not match git tree"}
	}
	if blobHash != nil {
		gotSHA := hex.EncodeToString(blobHash.Sum(nil))
		if !strings.EqualFold(gotSHA, f.BlobSHA) {
			return &scmfetch.Error{Kind: scmfetch.KindUpstream, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "raw file blob SHA mismatch"}
		}
	}
	return nil
}

// FetchFolder resolves s, lists its tree, downloads
// /api/v4/projects/{id}/repository/archive.tar.gz?sha={sha}[&path={path}], and
// extracts it exclusively via scmfetch.ExtractTarGz into dst (*os.Root) with
// git blob SHA-1 verification and mid-stream size limits. On any extraction or
// verification error, newly created entries in dst are removed so nothing is
// left extracted.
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

	if l.MaxDownload <= 0 || l.MaxUnpacked <= 0 {
		return scmfetch.FolderResult{}, &scmfetch.Error{
			Kind:     scmfetch.KindTooLarge,
			Provider: scm.GitLab,
			Repo:     repoSlug,
			CredKind: cred.Kind,
			Hint:     "tarball fetch requires positive MaxDownload and MaxUnpacked limits",
		}
	}

	q := url.Values{}
	q.Set("sha", resolved.CommitSHA)
	subPath := strings.Trim(resolvedSrc.Path, "/")
	if subPath != "" {
		q.Set("path", subPath)
	}
	u := c.endpoint.projectAPIURL(resolvedSrc.Repo) + "/repository/archive.tar.gz?" + q.Encode()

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
		TooLargeErr: &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.GitLab, Repo: repoSlug, CredKind: cred.Kind, Hint: "archive download exceeds MaxDownload"},
	}

	// Peek initial bytes to catch HTML sign-in pages even if Content-Type was omitted.
	br := bufio.NewReaderSize(body, 64)
	peek, _ := br.Peek(16)
	if isHTMLResponse(resp.Header, peek) {
		return scmfetch.FolderResult{}, ClassifyStatus(resp.Status, resp.Header, peek, repoSlug, cred, c.clock())
	}

	preExisting := snapshotRootEntries(dst)

	res, err := scmfetch.ExtractTarGz(br, dst, scmfetch.TarExtractOptions{
		Provider:    scm.GitLab,
		Repo:        repoSlug,
		SubPath:     subPath,
		ExpectedSHA: resolved.CommitSHA,
		Tree:        &tree,
		Limits:      l,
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
		return nil, nil, &scmfetch.Error{Kind: scmfetch.KindTooLarge, Provider: scm.GitLab, Repo: repo, CredKind: cred.Kind, Hint: "API response exceeds limit"}
	}
	if isHTMLResponse(resp.Header, body) {
		return nil, nil, ClassifyStatus(resp.Status, resp.Header, body, repo, cred, c.clock())
	}
	return body, resp.Header, nil
}

func (c *Client) doAPI(ctx context.Context, req scmfetch.Request, repo string, cred scmfetch.Credential) (*scmfetch.Response, error) {
	if !cred.IsAnonymous() {
		req.Authorization = scm.GitLab.APIAuth(cred.Token)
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
		Provider:   scm.GitLab,
		Status:     http.StatusTooManyRequests,
		RetryAfter: ra,
		Repo:       repo,
		CredKind:   cred.Kind,
		Hint:       cred.Hint,
	}
}

func (c *Client) do(ctx context.Context, req scmfetch.Request, repo string, cred scmfetch.Credential) (*scmfetch.Response, error) {
	if c.doer == nil {
		return nil, &scmfetch.Error{Kind: scmfetch.KindUnreachable, Provider: scm.GitLab, Repo: repo, Hint: "no HTTP transport configured"}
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
					return nil, &scmfetch.Error{Kind: scmfetch.KindTimeout, Provider: scm.GitLab, Repo: repo, CredKind: cred.Kind}
				}
			}
			status := 0
			if lastErr != nil {
				status = lastErr.Status
			}
			slog.WarnContext(ctx, "gitlabfetch: retrying request after backoff",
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
				return nil, &scmfetch.Error{Kind: scmfetch.KindTimeout, Provider: scm.GitLab, Repo: repo, CredKind: cred.Kind}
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

func parseNextLink(header http.Header) string {
	if header == nil {
		return ""
	}
	for _, raw := range header.Values("Link") {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if !strings.HasPrefix(part, "<") {
				continue
			}
			end := strings.Index(part, ">")
			if end < 0 {
				continue
			}
			linkURL := strings.TrimSpace(part[1:end])
			params := part[end+1:]
			for _, param := range strings.Split(params, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
				if !ok {
					continue
				}
				if strings.EqualFold(strings.TrimSpace(k), "rel") {
					v = strings.Trim(strings.TrimSpace(v), `"`)
					if strings.EqualFold(v, "next") {
						return linkURL
					}
				}
			}
		}
	}
	return ""
}

func validateNextTreeURL(raw string, expectedBase *url.URL) (string, error) {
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
	if u.EscapedPath() != expectedBase.EscapedPath() {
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
