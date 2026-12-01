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
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/util/rootopen"
)

// ShouldUseRaw reports whether tree qualifies for the per-file raw download
// strategy under l and the client's fallback thresholds (clientMaxFiles,
// clientMaxBytes). Negative thresholds disable the raw strategy; zero falls
// back to client thresholds and then DefaultRawMaxFiles / DefaultRawMaxBytes.
// Any file with an unknown size (< 0) or an overflowing byte sum returns false.
func ShouldUseRaw(tree *Tree, l Limits, clientMaxFiles int, clientMaxBytes int64) bool {
	if tree == nil || tree.Truncated {
		return false
	}
	maxFiles := l.RawMaxFiles
	if maxFiles == 0 {
		maxFiles = clientMaxFiles
	}
	if maxFiles == 0 {
		maxFiles = DefaultRawMaxFiles
	}
	if maxFiles < 0 {
		return false
	}
	maxBytes := l.RawMaxBytes
	if maxBytes == 0 {
		maxBytes = clientMaxBytes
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

// RawWriteOptions configures WriteRawFiles.
type RawWriteOptions struct {
	Provider    scm.Provider
	Repo        string
	CredKind    CredKind
	Limits      Limits
	Concurrency int
	// Fetch streams the contents of f into w and enforces per-file size/integrity checks.
	Fetch func(ctx context.Context, f File, w io.Writer) error
}

// WriteRawFiles materializes every regular file listed in tree into dst
// (*os.Root) using bounded-concurrency calls to opts.Fetch, enforcing the
// shared SCM filesystem invariants (ValidRelativePath, .git skip, O_EXCL
// writes, normalized 0644/0755 modes, MaxFiles/MaxFileBytes/MaxTotal/MaxNameBytes).
// On any error, all entries newly created in dst during this call are removed
// so partial output is never left behind.
func WriteRawFiles(ctx context.Context, tree *Tree, dst *os.Root, opts RawWriteOptions) (ExtractResult, error) {
	l := opts.Limits.WithDefaults()
	prov := opts.Provider
	repo := opts.Repo

	if err := ctx.Err(); err != nil {
		return ExtractResult{}, &Error{Kind: KindTimeout, Provider: prov, Repo: repo, CredKind: opts.CredKind, Err: err}
	}
	if tree == nil || opts.Fetch == nil {
		return ExtractResult{}, &Error{Kind: KindInvalidSource, Provider: prov, Repo: repo, CredKind: opts.CredKind, Hint: "missing tree or raw file fetcher"}
	}

	preExisting := snapshotRootEntries(dst)
	cleanup := func() {
		cleanupNewRootEntries(dst, preExisting)
	}

	var plannedTotal int64
	createdDirs := make(map[string]struct{})
	seenPaths := make(map[string]struct{}, len(tree.Files))
	files := make([]File, 0, len(tree.Files))

	for _, f := range tree.Files {
		if !ValidRelativePath(f.Path) {
			cleanup()
			return ExtractResult{}, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, CredKind: opts.CredKind, Hint: "unsafe file path in repository tree"}
		}
		if HasDotGitSegment(f.Path) {
			continue
		}
		if _, dup := seenPaths[f.Path]; dup {
			cleanup()
			return ExtractResult{}, &Error{Kind: KindUnsupportedContent, Provider: prov, Repo: repo, CredKind: opts.CredKind, Hint: "duplicate file path in repository tree"}
		}
		seenPaths[f.Path] = struct{}{}

		if l.MaxNameBytes > 0 && len(f.Path) > l.MaxNameBytes {
			cleanup()
			return ExtractResult{}, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, CredKind: opts.CredKind, Hint: "file path exceeds maximum name length"}
		}
		if f.Size < 0 || (l.MaxFileBytes > 0 && f.Size > l.MaxFileBytes) {
			cleanup()
			return ExtractResult{}, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, CredKind: opts.CredKind, Hint: "file exceeds maximum file size"}
		}
		if f.Size > math.MaxInt64-plannedTotal || (l.MaxTotal > 0 && f.Size > l.MaxTotal-plannedTotal) {
			cleanup()
			return ExtractResult{}, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, CredKind: opts.CredKind, Hint: "directory exceeds maximum total size"}
		}
		plannedTotal += f.Size
		files = append(files, f)
		if l.MaxFiles > 0 && len(files) > l.MaxFiles {
			cleanup()
			return ExtractResult{}, &Error{Kind: KindTooLarge, Provider: prov, Repo: repo, CredKind: opts.CredKind, Hint: "directory exceeds maximum file count"}
		}
		if dir := path.Dir(f.Path); dir != "." && dir != "" {
			if _, ok := createdDirs[dir]; !ok {
				d, err := rootopen.MkdirAll(dst, dir, 0o755)
				if err != nil {
					cleanup()
					return ExtractResult{}, err
				}
				_ = d.Close()
				createdDirs[dir] = struct{}{}
			}
		}
	}

	if len(files) == 0 {
		return ExtractResult{}, nil
	}

	concurrency := opts.Concurrency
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
					recordErr(&Error{Kind: KindTimeout, Provider: prov, Repo: repo, CredKind: opts.CredKind, Err: err})
					return
				}
				mode := NormalizeArchiveMode(int64(f.Mode))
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
				cw := &countingWriter{w: out}
				fetchErr := opts.Fetch(fileCtx, f, cw)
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

				mu.Lock()
				over := cw.n > math.MaxInt64-totalWritten || (l.MaxTotal > 0 && cw.n > l.MaxTotal-totalWritten)
				if !over {
					totalWritten += cw.n
					completed++
				}
				mu.Unlock()
				if over {
					recordErr(&Error{Kind: KindTooLarge, Provider: prov, Repo: repo, CredKind: opts.CredKind, Hint: "fetched files exceed MaxTotal"})
					return
				}
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		cleanup()
		return ExtractResult{}, firstErr
	}
	return ExtractResult{
		Files: completed,
		Bytes: totalWritten,
	}, nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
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
