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
	"encoding/json"
	"io"
	"math"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

const (
	gitModeSymlink   = "120000"
	gitModeSubmodule = "160000"

	// maxTreeResponseBytes bounds how much of a git trees API response is read.
	// GitHub itself stops listing (and sets truncated) at about 7 MB.
	maxTreeResponseBytes int64 = 16 << 20
)

// File is one regular file listed in a GitHub git tree.
type File = scmfetch.File

// Tree is the decoded listing of a folder's git tree at a commit.
type Tree = scmfetch.Tree

type rawTreeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Size int64  `json:"size"`
}

// RootTree is a decoded recursive root git tree for a commit, suitable for
// memoizing across multiple subfolder lookups at the same commit.
type RootTree struct {
	TreeSHA   string
	Truncated bool
	repo      string
	entries   []rawTreeEntry
	estBytes  int64
}

// EstimatedBytes returns a conservative in-memory size estimate for rt, used
// by callers to bound memo memory.
func (rt RootTree) EstimatedBytes() int64 {
	return rt.estBytes
}

// Slice extracts the subfolder at subpath from rt and validates its entries
// against l using the same rules as ListTree. When rt.Truncated is true, Slice
// returns (Tree{Truncated: true}, false, nil). When subpath is non-empty and
// no matching "tree" entry exists in rt, Slice returns (Tree{}, false, nil) so
// callers can fall back to per-path ListTree.
func (rt RootTree) Slice(subpath string, l Limits) (Tree, bool, error) {
	if rt.Truncated {
		return Tree{Truncated: true}, false, nil
	}
	trimmed := strings.Trim(subpath, "/")
	if trimmed == "" {
		tree, err := validateTreeEntries(rt.repo, rt.TreeSHA, rt.entries, l)
		return tree, true, err
	}

	prefix := trimmed + "/"
	var (
		treeSHA    string
		found      bool
		subEntries []rawTreeEntry
	)
	for _, e := range rt.entries {
		if e.Path == trimmed && e.Type == "tree" {
			treeSHA = e.SHA
			found = true
			continue
		}
		if strings.HasPrefix(e.Path, prefix) {
			sub := e
			sub.Path = strings.TrimPrefix(e.Path, prefix)
			subEntries = append(subEntries, sub)
		}
	}
	if !found {
		return Tree{}, false, nil
	}
	tree, err := validateTreeEntries(rt.repo, treeSHA, subEntries, l)
	return tree, true, err
}

func decodeRootTree(body io.Reader, repo string) (RootTree, error) {
	var resp struct {
		SHA       string         `json:"sha"`
		Truncated bool           `json:"truncated"`
		Tree      []rawTreeEntry `json:"tree"`
	}
	if err := json.NewDecoder(io.LimitReader(body, maxTreeResponseBytes)).Decode(&resp); err != nil {
		return RootTree{}, &Error{Kind: KindUpstream, Provider: scm.GitHub, Repo: repo, Hint: "invalid git tree response", Err: err}
	}
	if resp.Truncated {
		return RootTree{
			TreeSHA:   resp.SHA,
			Truncated: true,
			repo:      repo,
			estBytes:  128,
		}, nil
	}
	est := int64(128 + len(resp.SHA) + len(repo))
	for _, e := range resp.Tree {
		est += int64(80 + len(e.Path) + len(e.Mode) + len(e.Type) + len(e.SHA))
	}
	return RootTree{
		TreeSHA:  resp.SHA,
		repo:     repo,
		entries:  resp.Tree,
		estBytes: est,
	}, nil
}

// decodeTree decodes a GitHub git trees API JSON response and enforces l's
// pre-download limits (truncated tree, file count, per-file size, total size,
// name length, submodule/symlink policies, and unsafe path rejection).
func decodeTree(body io.Reader, repo string, l Limits) (Tree, error) {
	l = l.WithDefaults()
	var resp struct {
		SHA       string         `json:"sha"`
		Truncated bool           `json:"truncated"`
		Tree      []rawTreeEntry `json:"tree"`
	}
	if err := json.NewDecoder(io.LimitReader(body, maxTreeResponseBytes)).Decode(&resp); err != nil {
		return Tree{}, &Error{Kind: KindUpstream, Provider: scm.GitHub, Repo: repo, Hint: "invalid git tree response", Err: err}
	}

	if resp.Truncated && l.MaxFiles > 0 {
		return Tree{
				TreeSHA:   resp.SHA,
				Truncated: resp.Truncated,
			}, &Error{
				Kind:     KindTooLarge,
				Provider: scm.GitHub,
				Repo:     repo,
				Hint:     "GitHub truncated the directory tree (too many entries)",
			}
	}
	tree, err := validateTreeEntries(repo, resp.SHA, resp.Tree, l)
	tree.Truncated = resp.Truncated
	return tree, err
}

func validateTreeEntries(repo, treeSHA string, entries []rawTreeEntry, l Limits) (Tree, error) {
	l = l.WithDefaults()
	tree := Tree{
		TreeSHA: treeSHA,
	}

	var totalBytes int64
	for _, e := range entries {
		if e.Type == "commit" || e.Mode == gitModeSubmodule {
			if l.OnSubmodule == PolicyReject {
				return Tree{}, &Error{
					Kind:     KindUnsupportedContent,
					Provider: scm.GitHub,
					Repo:     repo,
					Hint:     "directory contains a git submodule",
				}
			}
			continue
		}
		if e.Type != "blob" {
			continue
		}
		if e.Mode == gitModeSymlink {
			if l.OnSymlink == PolicyReject {
				return Tree{}, &Error{
					Kind:     KindUnsupportedContent,
					Provider: scm.GitHub,
					Repo:     repo,
					Hint:     "directory contains a symlink",
				}
			}
			continue
		}
		if !scmfetch.ValidRelativePath(e.Path) {
			return Tree{}, &Error{
				Kind:     KindUnsupportedContent,
				Provider: scm.GitHub,
				Repo:     repo,
				Hint:     "unsafe file path in git tree",
			}
		}
		if scmfetch.HasDotGitSegment(e.Path) {
			continue
		}
		if len(e.Path) > l.MaxNameBytes {
			return Tree{}, &Error{
				Kind:     KindTooLarge,
				Provider: scm.GitHub,
				Repo:     repo,
				Hint:     "file path exceeds maximum name length",
			}
		}
		if e.Size < 0 || (l.MaxFileBytes > 0 && e.Size > l.MaxFileBytes) {
			return Tree{}, &Error{
				Kind:     KindTooLarge,
				Provider: scm.GitHub,
				Repo:     repo,
				Hint:     "file exceeds maximum file size",
			}
		}
		if e.Size > math.MaxInt64-totalBytes || (l.MaxTotal > 0 && e.Size > l.MaxTotal-totalBytes) {
			return Tree{}, &Error{
				Kind:     KindTooLarge,
				Provider: scm.GitHub,
				Repo:     repo,
				Hint:     "directory exceeds maximum total size",
			}
		}
		totalBytes += e.Size
		tree.Files = append(tree.Files, File{
			Path:    e.Path,
			Mode:    scmfetch.NormalizeGitMode(e.Mode),
			Size:    e.Size,
			BlobSHA: e.SHA,
		})
		if l.MaxFiles > 0 && len(tree.Files) > l.MaxFiles {
			return Tree{}, &Error{
				Kind:     KindTooLarge,
				Provider: scm.GitHub,
				Repo:     repo,
				Hint:     "directory exceeds maximum file count",
			}
		}
	}
	return tree, nil
}
