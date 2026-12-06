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

package scmfetch

import (
	"context"
	"errors"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
)

// Folder materialization strategy names reported in FolderResult.Strategy.
const (
	StrategyRaw     = "raw"
	StrategyTarball = "tarball"
	StrategyZip     = "zip"
)

// Source is a canonical SCM repository folder location.
type Source struct {
	Repo scm.Repo
	// Ref may be "" (default branch), a branch name (which may contain '/'),
	// a tag, or a full 40-character lowercase hex commit SHA.
	Ref string
	// Path is the sub-path inside the repository ("" for repository root).
	Path string
	// RefAmbiguous holds the raw segments of a provider web URL when the
	// ref/path split is ambiguous (e.g. GitHub /tree/<ref>/<path> or Bitbucket
	// /src/<ref>/<path> with slashed branches) so ResolveRef can disambiguate.
	RefAmbiguous []string
}

// File is one regular file listed in an SCM repository tree.
type File struct {
	Path string
	Mode os.FileMode // normalized 0o644 or 0o755
	// Size is the file size in bytes, or -1 when the provider listing omits it.
	Size int64
	// BlobSHA is the git blob SHA-1 when the provider returns it; "" otherwise.
	BlobSHA string
}

// Tree is the decoded listing of a folder's tree at a commit.
type Tree struct {
	TreeSHA   string
	Files     []File
	Truncated bool
}

// RefKind classifies what a ResolvedRef resolved from.
type RefKind string

const (
	RefBranch  RefKind = "branch"
	RefTag     RefKind = "tag"
	RefSHA     RefKind = "sha"
	RefDefault RefKind = "default"
)

// ResolvedRef is the result of Fetcher.ResolveRef.
type ResolvedRef struct {
	CommitSHA string
	Ref       string
	Kind      RefKind
	ETag      string
}

// FolderResult describes a materialized folder returned by Fetcher.FetchFolder.
type FolderResult struct {
	CommitSHA string
	// Ref is the resolved git ref name (e.g. "release/v1", "main") when known.
	Ref     string
	TreeSHA string
	Files   int
	Bytes   int64
	// Skipped records non-fatal skipped entries. Counts are populated by the
	// archive strategy (the raw strategy leaves Skipped zero).
	Skipped  SkipCounts
	Strategy string
}

// Fetcher is the provider-neutral interface for fetching repository content
// from an SCM host without shelling out to git.
type Fetcher interface {
	Provider() scm.Provider
	// ParseWebURL strictly parses a provider web URL (https, no userinfo,
	// port 443, no query except provider-required).
	ParseWebURL(raw string) (Source, error)
	ResolveRef(ctx context.Context, s Source, c Credential) (ResolvedRef, Source, error)
	ListTree(ctx context.Context, s Source, commitSHA string, c Credential, l Limits) (Tree, error)
	FetchFile(ctx context.Context, s Source, commitSHA string, f File, c Credential, w io.Writer) error
	FetchFolder(ctx context.Context, s Source, c Credential, dst *os.Root, l Limits) (FolderResult, error)
	// AllowedHosts returns the fixed endpoint set this fetcher may contact,
	// including any redirect targets.
	AllowedHosts() []string
}

var fullSHARe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// IsFullCommitSHA reports whether s is a 40-character lowercase hex git commit SHA.
func IsFullCommitSHA(s string) bool {
	return fullSHARe.MatchString(s)
}

// ValidRelativePath rejects empty paths, backslashes, NUL bytes, leading or
// trailing slashes, doubled slashes, and "." or ".." segments.
func ValidRelativePath(p string) bool {
	if p == "" || strings.ContainsAny(p, "\\\x00") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// HasDotGitSegment reports whether any slash-separated segment of p is ".git".
func HasDotGitSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".git" {
			return true
		}
	}
	return false
}

// NormalizeGitMode converts a git tree mode string (e.g. "100755", "100644")
// into normalized 0o755 (any execute bit) or 0o644.
func NormalizeGitMode(gitMode string) os.FileMode {
	if v, err := strconv.ParseUint(gitMode, 8, 32); err == nil {
		if v&0o111 != 0 {
			return 0o755
		}
	}
	return 0o644
}

// NormalizeArchiveMode converts a tar/archive integer mode into normalized
// 0o755 (any execute bit) or 0o644.
func NormalizeArchiveMode(archiveMode int64) os.FileMode {
	if archiveMode&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

// SegmentsMatchPrefix reports whether full begins with prefix.
func SegmentsMatchPrefix(full, prefix []string) bool {
	if len(prefix) > len(full) {
		return false
	}
	for i := range prefix {
		if full[i] != prefix[i] {
			return false
		}
	}
	return true
}

// ErrStreamTooLarge is the default error returned by StreamCapReader when the
// stream exceeds its byte cap.
var ErrStreamTooLarge = errors.New("stream exceeds byte limit")

// NewStreamCapReader returns an io.Reader that reads at most maxBytes from r
// and returns tooLargeErr (or ErrStreamTooLarge if nil) as soon as r produces
// a byte beyond maxBytes.
func NewStreamCapReader(r io.Reader, maxBytes int64, tooLargeErr error) io.Reader {
	return &StreamCapReader{
		R:           r,
		Remaining:   maxBytes,
		TooLargeErr: tooLargeErr,
	}
}

// StreamCapReader wraps an io.Reader and fails with TooLargeErr (or
// ErrStreamTooLarge if nil) if more than Remaining bytes are read.
type StreamCapReader struct {
	R           io.Reader
	Remaining   int64
	TooLargeErr error
}

func (c *StreamCapReader) errLimit() error {
	if c.TooLargeErr != nil {
		return c.TooLargeErr
	}
	return ErrStreamTooLarge
}

func (c *StreamCapReader) Read(p []byte) (int, error) {
	if c.Remaining < 0 {
		return 0, c.errLimit()
	}
	if len(p) == 0 {
		return 0, nil
	}
	if int64(len(p)) > c.Remaining+1 {
		p = p[:c.Remaining+1]
	}
	n, err := c.R.Read(p)
	if int64(n) > c.Remaining {
		allowed := int(c.Remaining)
		c.Remaining = -1
		return allowed, c.errLimit()
	}
	c.Remaining -= int64(n)
	return n, err
}
