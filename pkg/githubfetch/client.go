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
	"crypto/sha1" //nolint:gosec // git blob object IDs are SHA-1
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/util/rootopen"
)

// Folder materialization strategy names reported in FolderResult.Strategy.
const (
	StrategyRaw     = scmfetch.StrategyRaw
	StrategyTarball = scmfetch.StrategyTarball
)

// RefKind classifies what a ResolvedRef resolved from.
type RefKind = scmfetch.RefKind

const (
	RefBranch  = scmfetch.RefBranch
	RefTag     = scmfetch.RefTag
	RefSHA     = scmfetch.RefSHA
	RefDefault = scmfetch.RefDefault
)

// ResolvedRef is the result of Client.ResolveRef.
type ResolvedRef = scmfetch.ResolvedRef

// FolderResult describes a materialized folder returned by Client.FetchFolder.
type FolderResult = scmfetch.FolderResult

// Options configures a Client.
type Options struct {
	Endpoint Endpoint
	Doer     Doer
	Cooldown *Cooldown
	Clock    func() time.Time
	// MaxRetries caps transient 5xx and network retries per HTTP call (0 means
	// no retries; negative values are treated as 0).
	MaxRetries int
	// RawMaxFiles sets the default maximum file count for the raw strategy in
	// FetchFolder when Limits.RawMaxFiles is zero (0 defaults to
	// DefaultRawMaxFiles; negative disables raw and forces tarball).
	RawMaxFiles int
	// RawMaxBytes sets the default maximum total bytes for the raw strategy in
	// FetchFolder when Limits.RawMaxBytes is zero (0 defaults to
	// DefaultRawMaxBytes; negative disables raw and forces tarball).
	RawMaxBytes int64
	// RawConcurrency bounds concurrent per-file raw downloads in FetchFolder
	// (<= 0 defaults to DefaultRawConcurrency).
	RawConcurrency int
}

// Client resolves refs, lists trees, and fetches folders from GitHub.
type Client struct {
	endpoint       Endpoint
	doer           Doer
	cooldown       *Cooldown
	clock          func() time.Time
	maxRetries     int
	rawMaxFiles    int
	rawMaxBytes    int64
	rawConcurrency int
}

// New constructs a Client with defaults for omitted fields.
func New(opts Options) *Client {
	ep := opts.Endpoint.withDefaults()
	cd := opts.Cooldown
	if cd == nil {
		cd = SharedCooldown()
	}
	clk := opts.Clock
	if clk == nil {
		clk = time.Now
	}
	retries := opts.MaxRetries
	if retries < 0 {
		retries = 0
	}
	concurrency := opts.RawConcurrency
	if concurrency <= 0 {
		concurrency = DefaultRawConcurrency
	}
	return &Client{
		endpoint:       ep,
		doer:           opts.Doer,
		cooldown:       cd,
		clock:          clk,
		maxRetries:     retries,
		rawMaxFiles:    opts.RawMaxFiles,
		rawMaxBytes:    opts.RawMaxBytes,
		rawConcurrency: concurrency,
	}
}

// Endpoint returns the client's effective Endpoint.
func (c *Client) Endpoint() Endpoint { return c.endpoint }

// ResolveRef resolves s to a 40-hex commit SHA and returns the disambiguated
// Source (with Ref and Path finalized and RefAmbiguous cleared).
//
//   - Full 40-hex SHA: no network call.
//   - Anonymous credentials (CredAnonymous): tries git smart-HTTP info/refs
//     first so public ref resolution does not spend GitHub's 60/hr REST quota,
//     falling back to the REST paths below on error or unadvertised refs.
//   - Ambiguous /tree/a/b/c: queries git/matching-refs/heads/{a} then
//     git/matching-refs/tags/{a} and picks the longest matching segment prefix.
//   - Empty ref: queries /repos/{o}/{r} for default_branch, then resolves it.
//   - Unambiguous ref: queries /repos/{o}/{r}/commits/{PathEscape(ref)} with
//     Accept: application/vnd.github.sha.
func (c *Client) ResolveRef(ctx context.Context, s Source, cred Credential) (ResolvedRef, Source, error) {
	res, resolved, _, err := c.ResolveRefConditional(ctx, s, cred, "")
	return res, resolved, err
}

// MaxETagBytes bounds the length of an ETag accepted for conditional
// If-None-Match requests or returned in ResolvedRef.ETag. Standard HTTP/GitHub
// ETags are ~30-70 bytes; values longer than this (or containing CR/LF) are
// dropped as defense in depth against oversized or malformed headers.
const MaxETagBytes = 256

func sanitizeETag(etag string) string {
	if etag == "" || len(etag) > MaxETagBytes || strings.ContainsAny(etag, "\r\n") {
		return ""
	}
	return etag
}

// ResolveRefConditional resolves s like ResolveRef, sending If-None-Match when
// ifNoneMatch is non-empty (both for unambiguous refs via commits/{ref} and for
// multi-segment /tree/<rest> RefAmbiguous URLs via git/matching-refs). ETags
// containing CR/LF or exceeding MaxETagBytes are dropped.
//
// For anonymous credentials (CredAnonymous), git smart-HTTP info/refs is tried
// first regardless of ifNoneMatch because GitHub counts anonymous 304 responses
// against the 60/hr REST rate limit. When smart-HTTP succeeds, notModified is
// false and res.ETag is "" so callers compare the fresh CommitSHA and clear any
// previously stored ETag; if smart-HTTP fails or the ref is unadvertised, the
// request falls back to conditional REST with ifNoneMatch.
//
// When GitHub REST answers 304 Not Modified, notModified is true, res.ETag
// carries the sanitized response ETag (or ifNoneMatch when omitted), and
// res.CommitSHA is empty so the caller retains its cached SHA and extends TTL
// without re-listing the tree. If GitHub rejects a conditional request (one
// that actually sent If-None-Match) with 412 or 400, ResolveRefConditional
// falls back once to an unconditional resolve; unconditional requests are never
// retried on 400/412.
func (c *Client) ResolveRefConditional(ctx context.Context, s Source, cred Credential, ifNoneMatch string) (res ResolvedRef, resolved Source, notModified bool, err error) {
	if s.Owner == "" || s.Repo == "" {
		return ResolvedRef{}, s, false, &Error{Kind: KindInvalidSource, Provider: scm.GitHub, Hint: "missing owner or repo"}
	}
	if strings.Contains(s.Ref, ":") {
		return ResolvedRef{}, s, false, &Error{Kind: KindInvalidSource, Provider: scm.GitHub, Repo: s.RepoSlug(), Hint: "ref must not contain ':'"}
	}
	ifNoneMatch = sanitizeETag(ifNoneMatch)

	// Fast path: unambiguous full 40-hex commit SHA requires no network call.
	if len(s.RefAmbiguous) == 0 && IsFullCommitSHA(s.Ref) {
		return ResolvedRef{
			CommitSHA: s.Ref,
			Ref:       s.Ref,
			Kind:      RefSHA,
		}, s, false, nil
	}

	// Anonymous ref resolution: try git smart-HTTP info/refs first regardless
	// of ifNoneMatch so public repos do not spend GitHub's 60/hr REST API quota
	// (GitHub still counts anonymous 304 responses against the primary rate
	// limit). On success, return notModified=false with ETag "" so callers
	// compare the SHA and clear any stale ETag on the cache row. Any error,
	// oversize response, malformed pkt-line, or unadvertised ref falls back to
	// the (conditional) REST API path below (unless ctx is already cancelled).
	if cred.IsAnonymous() && cred.Kind == CredAnonymous {
		if res, resolved, ok := c.tryResolveRefSmartHTTP(ctx, s); ok {
			return res, resolved, false, nil
		}
		if ctx.Err() != nil {
			return ResolvedRef{}, s, false, ClassifyRemoteFetchError(ctx.Err(), s.RepoSlug(), cred, c.clock())
		}
	}

	// Disambiguate multi-segment /tree/<rest> URLs via git/matching-refs.
	if len(s.RefAmbiguous) > 0 {
		matched, sha, kind, objType, rest, etag, notMod, err := c.disambiguateRef(ctx, s, cred, ifNoneMatch)
		if err != nil {
			return ResolvedRef{}, s, false, err
		}
		if notMod {
			return ResolvedRef{
				Kind: kind,
				ETag: etag,
			}, s, true, nil
		}
		resolved = s
		resolved.Ref = matched
		resolved.Path = strings.Join(rest, "/")
		resolved.RefAmbiguous = nil
		if objType == "commit" && IsFullCommitSHA(sha) {
			return ResolvedRef{
				CommitSHA: sha,
				Ref:       matched,
				Kind:      kind,
				ETag:      etag,
			}, resolved, false, nil
		}
		// Annotated tags (object.type == "tag") or non-commit refs: dereference
		// to the commit SHA via commits/{ref}, preserving the matching-refs ETag
		// so subsequent conditional calls on the ambiguous source match.
		res, _, err = c.resolveCommitSHA(ctx, resolved, matched, kind, cred, "")
		if err != nil {
			return ResolvedRef{}, s, false, err
		}
		if etag != "" {
			res.ETag = etag
		}
		return res, resolved, false, nil
	}

	// Empty ref: fetch repository metadata to discover default_branch.
	if s.Ref == "" {
		defBranch, err := c.fetchDefaultBranch(ctx, s, cred)
		if err != nil {
			return ResolvedRef{}, s, false, err
		}
		resolved = s
		resolved.Ref = defBranch
		res, notMod, err := c.resolveCommitSHA(ctx, resolved, defBranch, RefDefault, cred, ifNoneMatch)
		if err != nil {
			return ResolvedRef{}, s, false, err
		}
		return res, resolved, notMod, nil
	}

	// Unambiguous non-empty ref.
	res, notModified, err = c.resolveCommitSHA(ctx, s, s.Ref, RefBranch, cred, ifNoneMatch)
	if err != nil {
		return ResolvedRef{}, s, false, err
	}
	return res, s, notModified, nil
}

// CheckCommit probes /repos/{owner}/{repo}/commits/{commitSHA} directly without
// taking ResolveRef's offline SHA fast path. Used by callers to disambiguate a
// 404 from ListTree on a SHA-pinned ref (missing path at a valid commit vs
// revoked credential / missing repo or commit).
func (c *Client) CheckCommit(ctx context.Context, s Source, commitSHA string, cred Credential) error {
	if s.Owner == "" || s.Repo == "" || commitSHA == "" {
		return &Error{Kind: KindInvalidSource, Provider: scm.GitHub, Hint: "missing owner, repo, or commit SHA"}
	}
	_, _, err := c.resolveCommitSHA(ctx, s, commitSHA, RefSHA, cred, "")
	return err
}

type matchingRefEntry struct {
	Ref    string `json:"ref"`
	Object struct {
		Type string `json:"type"`
		SHA  string `json:"sha"`
	} `json:"object"`
}

// isInvalidConditionalError reports whether err is a 412 or 400 status that may
// indicate upstream rejected a conditional If-None-Match header. Callers must
// only consult this when the failed request actually sent If-None-Match.
func isInvalidConditionalError(err error) bool {
	var ghe *Error
	if !errors.As(err, &ghe) {
		return false
	}
	return ghe.Status == http.StatusPreconditionFailed || ghe.Status == http.StatusBadRequest
}

func (c *Client) disambiguateRef(ctx context.Context, s Source, cred Credential, ifNoneMatch string) (refName, sha string, kind RefKind, objType string, pathRest []string, etag string, notModified bool, err error) {
	firstSeg := s.RefAmbiguous[0]
	sawRepoAccess := false

	// Try heads first (matches git ls-remote --heads precedence), then tags.
	for _, ns := range []struct {
		prefix string
		kind   RefKind
	}{
		{"refs/heads/", RefBranch},
		{"refs/tags/", RefTag},
	} {
		apiPath := "heads/" + url.PathEscape(firstSeg)
		if ns.kind == RefTag {
			apiPath = "tags/" + url.PathEscape(firstSeg)
		}
		u := c.endpoint.APIBase + "/repos/" + url.PathEscape(s.Owner) + "/" + url.PathEscape(s.Repo) +
			"/git/matching-refs/" + apiPath
		hdr := http.Header{"Accept": {"application/vnd.github+json"}}
		sentIfNoneMatch := ifNoneMatch != ""
		if sentIfNoneMatch {
			hdr.Set("If-None-Match", ifNoneMatch)
		}
		resp, err := c.doAPI(ctx, Request{URL: u, Header: hdr, MaxBytes: maxTreeResponseBytes}, s.RepoSlug(), cred)
		if err != nil && sentIfNoneMatch && isInvalidConditionalError(err) {
			ifNoneMatch = ""
			hdr = http.Header{"Accept": {"application/vnd.github+json"}}
			resp, err = c.doAPI(ctx, Request{URL: u, Header: hdr, MaxBytes: maxTreeResponseBytes}, s.RepoSlug(), cred)
		}
		if err != nil {
			var ghe *Error
			if errors.As(err, &ghe) && ghe.Kind == KindNotFound {
				continue
			}
			return "", "", "", "", nil, "", false, err
		}
		if resp.Status == http.StatusNotModified {
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			outETag := ifNoneMatch
			if resp.Header != nil {
				if got := sanitizeETag(resp.Header.Get("ETag")); got != "" {
					outETag = got
				}
			}
			return "", "", ns.kind, "", nil, outETag, true, nil
		}
		var respETag string
		if resp.Header != nil {
			respETag = sanitizeETag(resp.Header.Get("ETag"))
		}
		var entries []matchingRefEntry
		decErr := json.NewDecoder(io.LimitReader(resp.Body, maxTreeResponseBytes)).Decode(&entries)
		_ = resp.Body.Close()
		if decErr != nil {
			return "", "", "", "", nil, "", false, &Error{Kind: KindUpstream, Provider: scm.GitHub, Repo: s.RepoSlug(), Hint: "invalid matching-refs response", Err: decErr}
		}
		sawRepoAccess = true
		bestSegs := 0
		for _, e := range entries {
			if !strings.HasPrefix(e.Ref, ns.prefix) {
				continue
			}
			name := strings.TrimPrefix(e.Ref, ns.prefix)
			nameSegs := strings.Split(name, "/")
			if len(nameSegs) > len(s.RefAmbiguous) || len(nameSegs) <= bestSegs {
				continue
			}
			if scmfetch.SegmentsMatchPrefix(s.RefAmbiguous, nameSegs) {
				bestSegs = len(nameSegs)
				refName = name
				sha = e.Object.SHA
				kind = ns.kind
				objType = e.Object.Type
				pathRest = s.RefAmbiguous[len(nameSegs):]
			}
		}
		if bestSegs > 0 {
			return refName, sha, kind, objType, pathRest, respETag, false, nil
		}
	}

	return "", "", "", "", nil, "", false, &Error{
		Kind:           KindNotFound,
		Provider:       scm.GitHub,
		Status:         http.StatusNotFound,
		Repo:           s.RepoSlug(),
		CredKind:       cred.Kind,
		Hint:           cred.Hint,
		RepoAccessible: sawRepoAccess,
	}
}

func (c *Client) fetchDefaultBranch(ctx context.Context, s Source, cred Credential) (string, error) {
	u := c.endpoint.APIBase + "/repos/" + url.PathEscape(s.Owner) + "/" + url.PathEscape(s.Repo)
	hdr := http.Header{"Accept": {"application/vnd.github+json"}}
	resp, err := c.doAPI(ctx, Request{URL: u, Header: hdr, MaxBytes: 1 << 20}, s.RepoSlug(), cred)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	var meta struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&meta); err != nil {
		return "", &Error{Kind: KindUpstream, Provider: scm.GitHub, Repo: s.RepoSlug(), Hint: "invalid repository metadata response", Err: err}
	}
	if meta.DefaultBranch == "" {
		return "", &Error{Kind: KindUpstream, Provider: scm.GitHub, Repo: s.RepoSlug(), Hint: "repository metadata missing default_branch"}
	}
	return meta.DefaultBranch, nil
}

func (c *Client) resolveCommitSHA(ctx context.Context, s Source, ref string, kind RefKind, cred Credential, ifNoneMatch string) (ResolvedRef, bool, error) {
	u := c.endpoint.APIBase + "/repos/" + url.PathEscape(s.Owner) + "/" + url.PathEscape(s.Repo) +
		"/commits/" + url.PathEscape(ref)
	hdr := http.Header{"Accept": {"application/vnd.github.sha"}}
	sentIfNoneMatch := ifNoneMatch != ""
	if sentIfNoneMatch {
		hdr.Set("If-None-Match", ifNoneMatch)
	}
	resp, err := c.doAPI(ctx, Request{URL: u, Header: hdr, MaxBytes: 1024}, s.RepoSlug(), cred)
	if err != nil {
		if sentIfNoneMatch && isInvalidConditionalError(err) {
			return c.resolveCommitSHA(ctx, s, ref, kind, cred, "")
		}
		return ResolvedRef{}, false, err
	}
	if resp.Status == http.StatusNotModified {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		etag := ifNoneMatch
		if resp.Header != nil {
			if got := sanitizeETag(resp.Header.Get("ETag")); got != "" {
				etag = got
			}
		}
		return ResolvedRef{
			Ref:  ref,
			Kind: kind,
			ETag: etag,
		}, true, nil
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1024))
	_ = resp.Body.Close()
	if readErr != nil {
		return ResolvedRef{}, false, ClassifyRemoteFetchError(readErr, s.RepoSlug(), cred, c.clock())
	}
	sha := strings.TrimSpace(string(body))
	if !IsFullCommitSHA(sha) {
		return ResolvedRef{}, false, &Error{Kind: KindUpstream, Provider: scm.GitHub, Repo: s.RepoSlug(), Hint: "invalid commit SHA response"}
	}
	var etag string
	if resp.Header != nil {
		etag = sanitizeETag(resp.Header.Get("ETag"))
	}
	return ResolvedRef{
		CommitSHA: sha,
		Ref:       ref,
		Kind:      kind,
		ETag:      etag,
	}, false, nil
}

// ListTree lists the recursive git tree for s.Path at commitSHA and validates
// all entries against l before any file bytes are downloaded.
func (c *Client) ListTree(ctx context.Context, s Source, commitSHA string, cred Credential, l Limits) (Tree, error) {
	return c.listTree(ctx, s, commitSHA, cred, l, true)
}

// ListTreeShallow lists the non-recursive git tree for s.Path at commitSHA
// (without ?recursive=1). Its top-level TreeSHA is the folder's git tree SHA,
// suitable for lightweight drift checks without enumerating nested subtrees.
func (c *Client) ListTreeShallow(ctx context.Context, s Source, commitSHA string, cred Credential, l Limits) (Tree, error) {
	return c.listTree(ctx, s, commitSHA, cred, l, false)
}

// ListRootTree fetches the recursive git tree at the repository root for
// commitSHA without enforcing per-folder Limits on unrelated folders. Callers
// slice individual subfolders with RootTree.Slice, which enforces Limits on
// each sliced folder. When GitHub truncates the root tree, ListRootTree returns
// RootTree{Truncated: true} with a nil error so callers can fall back to
// per-path ListTree.
func (c *Client) ListRootTree(ctx context.Context, s Source, commitSHA string, cred Credential) (RootTree, error) {
	u := c.endpoint.APIBase + "/repos/" + url.PathEscape(s.Owner) + "/" + url.PathEscape(s.Repo) +
		"/git/trees/" + url.PathEscape(commitSHA) + "?recursive=1"
	hdr := http.Header{"Accept": {"application/vnd.github+json"}}
	resp, err := c.doAPI(ctx, Request{URL: u, Header: hdr, MaxBytes: maxTreeResponseBytes}, s.RepoSlug(), cred)
	if err != nil {
		return RootTree{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	return decodeRootTree(resp.Body, s.RepoSlug())
}

func (c *Client) listTree(ctx context.Context, s Source, commitSHA string, cred Credential, l Limits, recursive bool) (Tree, error) {
	treeish := url.PathEscape(commitSHA)
	if trimmed := strings.Trim(s.Path, "/"); trimmed != "" {
		treeish += ":" + escapePathSegments(trimmed)
	}
	u := c.endpoint.APIBase + "/repos/" + url.PathEscape(s.Owner) + "/" + url.PathEscape(s.Repo) +
		"/git/trees/" + treeish
	if recursive {
		u += "?recursive=1"
	}
	hdr := http.Header{"Accept": {"application/vnd.github+json"}}
	resp, err := c.doAPI(ctx, Request{URL: u, Header: hdr, MaxBytes: maxTreeResponseBytes}, s.RepoSlug(), cred)
	if err != nil {
		return Tree{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	return decodeTree(resp.Body, s.RepoSlug(), l)
}

// FetchFile downloads a single raw file at commitSHA into w, enforcing size
// limits mid-stream and verifying the git blob SHA ("blob <n>\0"+bytes) when
// f.BlobSHA is non-empty. Authorization is sent only for non-anonymous
// credentials under the Doer's hop-0 rules. A 429 or rate-limit response
// records into the shared cooldown for cred's scope.
//
// Because bytes are streamed directly to w as they arrive, w may hold partial
// or unverified content on any error; callers must discard it when FetchFile
// returns a non-nil error.
func (c *Client) FetchFile(ctx context.Context, s Source, commitSHA string, f File, cred Credential, w io.Writer) error {
	_, err := c.fetchFile(ctx, s, commitSHA, f, cred, w, 0)
	return err
}

// NewStreamCapReader returns an io.Reader that reads at most maxBytes from r
// and returns tooLargeErr (or a default limit error if nil) as soon as r
// produces a byte beyond maxBytes.
func NewStreamCapReader(r io.Reader, maxBytes int64, tooLargeErr error) io.Reader {
	return scmfetch.NewStreamCapReader(r, maxBytes, tooLargeErr)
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

func (c *Client) fetchFile(ctx context.Context, s Source, commitSHA string, f File, cred Credential, w io.Writer, maxFileBytes int64) (int64, error) {
	if s.Owner == "" || s.Repo == "" {
		return 0, &Error{Kind: KindInvalidSource, Provider: scm.GitHub, Hint: "missing owner or repo"}
	}
	if !IsFullCommitSHA(commitSHA) {
		return 0, &Error{Kind: KindInvalidSource, Provider: scm.GitHub, Repo: s.RepoSlug(), Hint: "commit SHA must be a full 40-character lowercase hex SHA"}
	}
	if !scmfetch.ValidRelativePath(f.Path) {
		return 0, &Error{Kind: KindUnsupportedContent, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "unsafe file path"}
	}
	if f.Size < 0 {
		return 0, &Error{Kind: KindTooLarge, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "invalid file size"}
	}
	if maxFileBytes > 0 && f.Size > maxFileBytes {
		return 0, &Error{Kind: KindTooLarge, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "file exceeds MaxFileBytes"}
	}

	expectExactSize := f.Size > 0 || f.BlobSHA != ""
	byteCap := f.Size
	if !expectExactSize {
		byteCap = maxFileBytes
		if byteCap <= 0 {
			byteCap = DefaultFetchFileMaxBytes
		}
	}
	reqMaxBytes := byteCap
	if reqMaxBytes <= 0 {
		// remotefetch treats MaxBytes == 0 as "fall back to fetcher default";
		// 1 byte caps Content-Length early while StreamCapReader enforces 0.
		reqMaxBytes = 1
	}

	req := Request{
		URL:      c.endpoint.RawURL(s, commitSHA, f.Path),
		MaxBytes: reqMaxBytes,
	}
	if !cred.IsAnonymous() {
		req.Authorization = "Bearer " + cred.Token
	}

	// Raw fetches do not consume REST API quota so they do not pre-block on
	// REST cooldown, but a 429/rate-limit response still records into cooldown.
	resp, err := c.do(ctx, req, s.RepoSlug(), cred, false)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	capR := &scmfetch.StreamCapReader{R: resp.Body, Remaining: byteCap}
	wt := &writeErrTracker{w: w}
	var dst io.Writer = wt
	var h io.Writer
	var blobHash interface{ Sum([]byte) []byte }
	if f.BlobSHA != "" {
		sh := sha1.New() //nolint:gosec // git blob object IDs are SHA-1
		_, _ = fmt.Fprintf(sh, "blob %d\x00", f.Size)
		h = sh
		blobHash = sh
		dst = io.MultiWriter(wt, h)
	}

	n, copyErr := io.Copy(dst, capR)
	if copyErr != nil {
		if wt.err != nil {
			return n, wt.err
		}
		if errors.Is(copyErr, scmfetch.ErrStreamTooLarge) {
			return n, &Error{Kind: KindTooLarge, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "raw file exceeds size limit"}
		}
		return n, ClassifyRemoteFetchError(copyErr, s.RepoSlug(), cred, c.clock())
	}

	if expectExactSize && n != f.Size {
		return n, &Error{Kind: KindUpstream, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "raw file size does not match git tree"}
	}
	if blobHash != nil {
		gotSHA := hex.EncodeToString(blobHash.Sum(nil))
		if !strings.EqualFold(gotSHA, f.BlobSHA) {
			return n, &Error{Kind: KindUpstream, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "raw file blob SHA mismatch"}
		}
	}
	return n, nil
}

// FetchFolder resolves s, lists and validates its git tree, and materializes
// its files into dst (*os.Root). Small, non-truncated folders (within
// RawMaxFiles and RawMaxBytes) are fetched per-file via raw.githubusercontent.com
// with bounded parallelism and git blob SHA verification; larger or truncated
// folders stream a single-pass tarball by commit SHA.
func (c *Client) FetchFolder(ctx context.Context, s Source, cred Credential, dst *os.Root, l Limits) (FolderResult, error) {
	l = l.WithDefaults()
	if l.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, l.Timeout)
		defer cancel()
	}

	resolved, resolvedSrc, err := c.ResolveRef(ctx, s, cred)
	if err != nil {
		return FolderResult{}, err
	}

	tree, err := c.ListTree(ctx, resolvedSrc, resolved.CommitSHA, cred, l)
	if err != nil {
		return FolderResult{}, err
	}

	res, err := c.fetchFolderMaterialize(ctx, resolvedSrc, resolved.CommitSHA, &tree, cred, dst, l)
	if err != nil {
		return FolderResult{}, err
	}
	res.Ref = resolvedSrc.Ref
	if res.Ref == "" {
		res.Ref = resolved.Ref
	}
	return res, nil
}

// FetchFolderResolved materializes a folder whose commitSHA and tree have
// already been resolved and validated by the caller (e.g., when a caller checks
// tree.TreeSHA for a no-op before downloading). tree must come from ListTree
// for the same source and commitSHA.
//
// Because files are written into dst as they arrive, dst may contain partial
// or incomplete files on any error; callers must discard dst when
// FetchFolderResolved returns a non-nil error.
func (c *Client) FetchFolderResolved(ctx context.Context, s Source, commitSHA string, tree *Tree, cred Credential, dst *os.Root, l Limits) (FolderResult, error) {
	l = l.WithDefaults()
	if l.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, l.Timeout)
		defer cancel()
	}
	return c.fetchFolderMaterialize(ctx, s, commitSHA, tree, cred, dst, l)
}

func (c *Client) fetchFolderMaterialize(ctx context.Context, s Source, commitSHA string, tree *Tree, cred Credential, dst *os.Root, l Limits) (FolderResult, error) {
	if c.shouldUseRaw(tree, l) {
		return c.fetchFolderRaw(ctx, s, commitSHA, tree, cred, dst, l)
	}
	return c.fetchFolderTarball(ctx, s, commitSHA, tree, cred, dst, l)
}

func (c *Client) shouldUseRaw(tree *Tree, l Limits) bool {
	if tree == nil || tree.Truncated {
		return false
	}
	maxFiles := l.RawMaxFiles
	if maxFiles == 0 {
		maxFiles = c.rawMaxFiles
	}
	if maxFiles == 0 {
		maxFiles = DefaultRawMaxFiles
	}
	if maxFiles < 0 {
		return false
	}
	maxBytes := l.RawMaxBytes
	if maxBytes == 0 {
		maxBytes = c.rawMaxBytes
	}
	if maxBytes == 0 {
		maxBytes = DefaultRawMaxBytes
	}
	if maxBytes < 0 {
		return false
	}
	if len(tree.Files) > maxFiles {
		return false
	}
	var total int64
	for _, f := range tree.Files {
		if f.Size < 0 || f.Size > maxBytes-total {
			return false
		}
		total += f.Size
	}
	return true
}

func (c *Client) fetchFolderRaw(ctx context.Context, s Source, commitSHA string, tree *Tree, cred Credential, dst *os.Root, l Limits) (FolderResult, error) {
	if err := ctx.Err(); err != nil {
		return FolderResult{}, &Error{Kind: KindTimeout, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Err: err}
	}

	// Validate every tree entry, skip .git segments (matching decodeTree and
	// extractTarGz for caller-supplied Trees passed to FetchFolderResolved),
	// and pre-create parent directories before launching parallel workers so
	// directory creation never races.
	var plannedTotal int64
	createdDirs := make(map[string]struct{})
	files := make([]File, 0, len(tree.Files))
	for _, f := range tree.Files {
		if !scmfetch.ValidRelativePath(f.Path) {
			return FolderResult{}, &Error{Kind: KindUnsupportedContent, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "unsafe file path in git tree"}
		}
		if scmfetch.HasDotGitSegment(f.Path) {
			continue
		}
		if len(f.Path) > l.MaxNameBytes {
			return FolderResult{}, &Error{Kind: KindTooLarge, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "file path exceeds maximum name length"}
		}
		if f.Size < 0 || (l.MaxFileBytes > 0 && f.Size > l.MaxFileBytes) {
			return FolderResult{}, &Error{Kind: KindTooLarge, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "file exceeds maximum file size"}
		}
		if f.Size > math.MaxInt64-plannedTotal || (l.MaxTotal > 0 && f.Size > l.MaxTotal-plannedTotal) {
			return FolderResult{}, &Error{Kind: KindTooLarge, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "directory exceeds maximum total size"}
		}
		plannedTotal += f.Size
		files = append(files, f)
		if l.MaxFiles > 0 && len(files) > l.MaxFiles {
			return FolderResult{}, &Error{Kind: KindTooLarge, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "directory exceeds maximum file count"}
		}
		if dir := path.Dir(f.Path); dir != "." && dir != "" {
			if _, ok := createdDirs[dir]; !ok {
				d, err := rootopen.MkdirAll(dst, dir, 0o755)
				if err != nil {
					return FolderResult{}, err
				}
				_ = d.Close()
				createdDirs[dir] = struct{}{}
			}
		}
	}

	if len(files) == 0 {
		return FolderResult{
			CommitSHA: commitSHA,
			TreeSHA:   tree.TreeSHA,
			Strategy:  StrategyRaw,
		}, nil
	}

	concurrency := c.rawConcurrency
	if concurrency <= 0 {
		concurrency = DefaultRawConcurrency
	}
	if concurrency > len(files) {
		concurrency = len(files)
	}

	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan File, len(files))
	for _, f := range files {
		jobs <- f
	}
	close(jobs)

	var (
		mu           sync.Mutex
		firstErr     error
		completed    int
		totalWritten int64
	)
	recordErr := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
		cancel()
	}

	var wg sync.WaitGroup
	wg.Add(concurrency)
	for range concurrency {
		go func() {
			defer wg.Done()
			for f := range jobs {
				if err := fetchCtx.Err(); err != nil {
					recordErr(&Error{Kind: KindTimeout, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Err: err})
					return
				}
				mode := scmfetch.NormalizeArchiveMode(int64(f.Mode))
				out, err := rootopen.OpenFileForWrite(dst, f.Path, uint32(mode), false)
				if err != nil {
					recordErr(fmt.Errorf("create raw file %q: %w", f.Path, err))
					return
				}
				// Apply the normalized mode independent of process umask.
				if err := out.Chmod(mode); err != nil { //winsec:not-protection normalize fetched file mode to 0644/0755
					_ = out.Close()
					_ = dst.Remove(f.Path)
					recordErr(err)
					return
				}

				fileCtx := fetchCtx
				var fileCancel context.CancelFunc
				if l.RequestTimeout > 0 {
					fileCtx, fileCancel = context.WithTimeout(fetchCtx, l.RequestTimeout)
				}
				n, fetchErr := c.fetchFile(fileCtx, s, commitSHA, f, cred, out, l.MaxFileBytes)
				closeErr := out.Close()
				if fileCancel != nil {
					fileCancel()
				}
				if fetchErr != nil {
					_ = dst.Remove(f.Path)
					recordErr(fetchErr)
					return
				}
				if closeErr != nil {
					_ = dst.Remove(f.Path)
					recordErr(closeErr)
					return
				}

				// Defence in depth: plannedTotal was already validated against
				// MaxTotal and each file is capped at f.Size, so this guards
				// against any future caller or File with Size==0 and BlobSHA=="".
				mu.Lock()
				over := n > math.MaxInt64-totalWritten || (l.MaxTotal > 0 && n > l.MaxTotal-totalWritten)
				if !over {
					totalWritten += n
					completed++
				}
				mu.Unlock()
				if over {
					recordErr(&Error{Kind: KindTooLarge, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "fetched files exceed MaxTotal"})
					return
				}
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		return FolderResult{}, firstErr
	}
	if err := ctx.Err(); err != nil {
		return FolderResult{}, &Error{Kind: KindTimeout, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Err: err}
	}
	if completed != len(files) {
		return FolderResult{}, &Error{Kind: KindTimeout, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "incomplete raw folder fetch"}
	}

	return FolderResult{
		CommitSHA: commitSHA,
		TreeSHA:   tree.TreeSHA,
		Files:     completed,
		Bytes:     totalWritten,
		Strategy:  StrategyRaw,
	}, nil
}

func (c *Client) fetchFolderTarball(ctx context.Context, s Source, commitSHA string, tree *Tree, cred Credential, dst *os.Root, l Limits) (FolderResult, error) {
	if l.MaxDownload <= 0 || l.MaxUnpacked <= 0 {
		return FolderResult{}, &Error{
			Kind:     KindTooLarge,
			Provider: scm.GitHub,
			Repo:     s.RepoSlug(),
			CredKind: cred.Kind,
			Hint:     "tarball fetch requires positive MaxDownload and MaxUnpacked limits",
		}
	}

	var req Request
	checkCooldown := false
	if !cred.IsAnonymous() {
		req = Request{
			URL:           c.endpoint.TarballURL(s, commitSHA),
			Authorization: "Bearer " + cred.Token,
			MaxBytes:      l.MaxDownload,
		}
		checkCooldown = true
	} else {
		req = Request{
			URL:      c.endpoint.ArchiveURL(s, commitSHA),
			MaxBytes: l.MaxDownload,
		}
	}

	resp, err := c.do(ctx, req, s.RepoSlug(), cred, checkCooldown)
	if err != nil {
		return FolderResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	body := &scmfetch.StreamCapReader{
		R:           resp.Body,
		Remaining:   l.MaxDownload,
		TooLargeErr: &Error{Kind: KindTooLarge, Provider: scm.GitHub, Repo: s.RepoSlug(), CredKind: cred.Kind, Hint: "archive download exceeds MaxDownload"},
	}
	files, written, skipped, err := extractTarGz(body, s.RepoSlug(), s.Path, commitSHA, tree, dst, l)
	if err != nil {
		return FolderResult{}, err
	}

	treeSHA := ""
	if tree != nil {
		treeSHA = tree.TreeSHA
	}
	return FolderResult{
		CommitSHA: commitSHA,
		TreeSHA:   treeSHA,
		Files:     files,
		Bytes:     written,
		Skipped:   skipped,
		Strategy:  StrategyTarball,
	}, nil
}

func (c *Client) doAPI(ctx context.Context, req Request, repo string, cred Credential) (*Response, error) {
	if !cred.IsAnonymous() {
		req.Authorization = "Bearer " + cred.Token
	}
	return c.do(ctx, req, repo, cred, true)
}

const maxRetryBackoff = 30 * time.Second

func (c *Client) activeCooldownError(scope, repo string, cred Credential) *Error {
	until, active := c.cooldown.Active(scope)
	if !active {
		return nil
	}
	ra := until.Sub(c.clock())
	if ra < 0 {
		ra = 0
	}
	return &Error{
		Kind:       KindRateLimited,
		Provider:   scm.GitHub,
		Status:     http.StatusTooManyRequests,
		RetryAfter: ra,
		Repo:       repo,
		CredKind:   cred.Kind,
		Hint:       cred.Hint,
	}
}

func (c *Client) do(ctx context.Context, req Request, repo string, cred Credential, checkCooldown bool) (*Response, error) {
	if c.doer == nil {
		return nil, &Error{Kind: KindUnreachable, Provider: scm.GitHub, Repo: repo, Hint: "no HTTP transport configured"}
	}
	scope := cred.EffectiveScope()
	if checkCooldown {
		if err := c.activeCooldownError(scope, repo, cred); err != nil {
			return nil, err
		}
	}

	attempts := c.maxRetries + 1
	if attempts < 1 {
		attempts = 1
	}

	var (
		lastErr           *Error
		lastRetryAfterRaw string
		lastRetryAfter    time.Duration
		hasRetryAfter     bool
	)
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if checkCooldown {
				if err := c.activeCooldownError(scope, repo, cred); err != nil {
					return nil, err
				}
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
					return nil, &Error{Kind: KindTimeout, Provider: scm.GitHub, Repo: repo, CredKind: cred.Kind}
				}
			}
			status := 0
			if lastErr != nil {
				status = lastErr.Status
			}
			slog.WarnContext(ctx, "githubfetch: retrying request after backoff",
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
				return nil, &Error{Kind: KindTimeout, Provider: scm.GitHub, Repo: repo, CredKind: cred.Kind}
			case <-time.After(backoff):
			}
		}

		conditional := req.Header != nil && req.Header.Get("If-None-Match") != ""
		resp, err := c.doer.Open(ctx, req)
		if err != nil {
			var fe *remotefetch.Error
			isRemoteFetchErr := errors.As(err, &fe)
			if conditional && isRemoteFetchErr && fe.Reason == remotefetch.ReasonStatus && fe.Status == http.StatusNotModified {
				c.cooldown.ClearIfElapsed(scope)
				return &Response{
					Status: http.StatusNotModified,
					Header: fe.Header,
					Body:   io.NopCloser(strings.NewReader("")),
				}, nil
			}
			ghe := ClassifyRemoteFetchError(err, repo, cred, c.clock())
			if ghe.Kind == KindRateLimited {
				d := ghe.RetryAfter
				if d <= 0 {
					d = CooldownDefault
				}
				c.cooldown.Record(scope, d)
				return nil, ghe
			}
			lastErr = ghe
			lastRetryAfterRaw, lastRetryAfter, hasRetryAfter = "", 0, false
			if isRemoteFetchErr && fe.Reason == remotefetch.ReasonStatus {
				lastRetryAfterRaw, lastRetryAfter, hasRetryAfter = scmfetch.ParseRetryAfterHeader(fe.Header, c.clock())
			}
			if isRetryableError(ghe) && attempt+1 < attempts {
				continue
			}
			return nil, ghe
		}

		if conditional && resp.Status == http.StatusNotModified {
			c.cooldown.ClearIfElapsed(scope)
			return resp, nil
		}

		if resp.Status < 200 || resp.Status >= 300 {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, secondaryLimitPeek))
			_ = resp.Body.Close()
			ghe := ClassifyStatus(resp.Status, resp.Header, snippet, repo, cred, c.clock())
			if ghe.Kind == KindRateLimited {
				d := ghe.RetryAfter
				if d <= 0 {
					d = CooldownDefault
				}
				c.cooldown.Record(scope, d)
				return nil, ghe
			}
			lastErr = ghe
			lastRetryAfterRaw, lastRetryAfter, hasRetryAfter = scmfetch.ParseRetryAfterHeader(resp.Header, c.clock())
			if isRetryableError(ghe) && attempt+1 < attempts {
				continue
			}
			return nil, ghe
		}

		c.cooldown.ClearIfElapsed(scope)
		return resp, nil
	}
	return nil, lastErr
}

func isRetryableError(e *Error) bool {
	if e == nil {
		return false
	}
	if e.Transient {
		return true
	}
	if e.Kind == KindUpstream && e.Status >= 500 && e.Status <= 599 {
		return true
	}
	return false
}
