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

package appbinding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/util/rootopen"
)

const (
	// MaxExternalTemplateURIs caps distinct external templates[].uri references
	// resolved for a single application manifest.
	MaxExternalTemplateURIs = 32

	// DefaultTemplateURIConcurrency bounds concurrent outbound GitHub ref
	// resolutions and folder fetches during external template resolution.
	DefaultTemplateURIConcurrency = 4

	// DefaultTemplateURITimeout bounds the overall wall-clock budget for
	// resolving all external template URIs in a single manifest when the
	// caller's context has no tighter deadline.
	DefaultTemplateURITimeout = 2 * time.Minute
)

// URITemplateResolveOptions configures external templates[].uri resolution and
// materialized tree staging.
type URITemplateResolveOptions struct {
	// Client is the githubfetch.Client used to resolve refs and fetch folders.
	Client *githubfetch.Client

	// FetchLimits bounds each individual GitHub folder fetch (defaults to
	// githubfetch.ImportHostedLimits() when zero).
	FetchLimits githubfetch.Limits

	// SourceLimits bounds the re-read of the staged application tree (defaults
	// to projectbundle.DefaultSourceLimits() when zero).
	SourceLimits projectbundle.SourceLimits

	// Concurrency bounds concurrent ref resolutions and folder fetches
	// (defaults to DefaultTemplateURIConcurrency when <= 0).
	Concurrency int

	// Timeout bounds the overall resolution budget (defaults to
	// DefaultTemplateURITimeout when <= 0).
	Timeout time.Duration

	// AcquireFetchGate, when non-nil, acquires the Hub's shared remote import
	// concurrency gate before making any outbound GitHub requests.
	AcquireFetchGate func(ctx context.Context) (release func(), err error)

	// CheckImportSource, when non-nil, validates the canonical GitHub HTTPS URL
	// for each external template against the Hub's import source policy.
	CheckImportSource func(sourceURL string) error

	// CredentialFor selects the GitHub credential for (owner, repo). When nil,
	// CredAnonymous is used.
	CredentialFor func(ctx context.Context, owner, repo string) githubfetch.Credential

	// MapFetchError, when non-nil, translates a raw githubfetch/scmfetch error
	// for a failing template (slug, normalizedURI) into a caller-safe error.
	MapFetchError func(slug, normalizedURI string, err error) error
}

// StageURITemplatesResult holds the staged bundle, index, resolved template
// provenance, and a cleanup function for any temporary staging directory.
type StageURITemplatesResult struct {
	Bundle            *projectbundle.Bundle
	Index             projectbundle.Index
	ResolvedTemplates []appsnapshot.ResolvedTemplate
	// Cleanup closes the staged bundle (if a new one was created) and removes
	// the temporary staging directory. Always safe to call.
	Cleanup func()
}

// ResolveAndStageURITemplates resolves all templates[].uri entries in
// rawBundle, materializes their files under templates/<slug>/ in a fresh Hub
// temporary staging directory (never mutating appDir), and re-reads the staged
// tree with SourceReadOptions{MaterializedURITemplates: true}.
//
// If rawBundle declares zero uri: templates, ResolveAndStageURITemplates
// short-circuits immediately with zero staging overhead and zero network calls,
// returning rawBundle and rawIdx directly.
func ResolveAndStageURITemplates(
	ctx context.Context,
	appDir string,
	rawBundle *projectbundle.Bundle,
	rawIdx projectbundle.Index,
	opts URITemplateResolveOptions,
) (*StageURITemplatesResult, error) {
	if rawBundle == nil || rawBundle.Manifest == nil {
		return nil, fmt.Errorf("application bundle is nil")
	}

	type uriItem struct {
		slug         string
		parsed       projectbundle.ParsedTemplateURI
		commitSHA    string
		resolvedPath string
		fetchKey     string
	}

	var items []*uriItem
	seenParsedKeys := make(map[string]struct{})
	for _, tmpl := range rawBundle.Manifest.Templates {
		if tmpl.URI == "" {
			continue
		}
		parsed, err := projectbundle.ParseTemplateURI(tmpl.URI)
		if err != nil {
			return nil, fmt.Errorf("template %q: %w", tmpl.Slug, err)
		}
		seenParsedKeys[parsed.DedupKey()] = struct{}{}
		items = append(items, &uriItem{
			slug:   tmpl.Slug,
			parsed: parsed,
		})
	}

	// Short-circuit completely when no templates[].uri entries are present.
	if len(items) == 0 {
		return &StageURITemplatesResult{
			Bundle:  rawBundle,
			Index:   rawIdx,
			Cleanup: func() {},
		}, nil
	}

	if len(seenParsedKeys) > MaxExternalTemplateURIs {
		return nil, fmt.Errorf("manifest declares %d distinct external template URIs (maximum %d)",
			len(seenParsedKeys), MaxExternalTemplateURIs)
	}

	// Check Hub import source policy before any outbound network calls.
	if opts.CheckImportSource != nil {
		checked := make(map[string]bool, len(items))
		for _, it := range items {
			refForPolicy := it.parsed.Source.Ref
			if refForPolicy == "" {
				refForPolicy = "main"
			}
			checkURL := "https://github.com/" + it.parsed.Source.Owner + "/" + it.parsed.Source.Repo +
				"/tree/" + refForPolicy + "/" + it.parsed.Source.Path
			if checked[checkURL] {
				continue
			}
			checked[checkURL] = true
			if err := opts.CheckImportSource(checkURL); err != nil {
				return nil, fmt.Errorf("template %q (%s): %w", it.slug, it.parsed.Normalized, err)
			}
		}
	}

	if opts.Client == nil {
		return nil, fmt.Errorf("github fetch client is not configured")
	}

	if opts.AcquireFetchGate != nil {
		release, err := opts.AcquireFetchGate(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTemplateURITimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = DefaultTemplateURIConcurrency
	}

	fetchLimits := opts.FetchLimits
	if fetchLimits.MaxFiles == 0 && fetchLimits.MaxTotal == 0 {
		fetchLimits = githubfetch.ImportHostedLimits()
	}

	sourceLimits := opts.SourceLimits
	if sourceLimits.MaxUnpackedBytes == 0 && sourceLimits.MaxFiles == 0 {
		sourceLimits = projectbundle.DefaultSourceLimits()
	}
	maxTemplateFileBytes := sourceLimits.MaxTemplateFileBytes
	if maxTemplateFileBytes <= 0 {
		maxTemplateFileBytes = projectbundle.HostedLimits().MaxTemplateFileBytes
	}
	maxTotalBytes := sourceLimits.MaxUnpackedBytes
	if maxTotalBytes <= 0 {
		maxTotalBytes = projectbundle.HostedLimits().MaxUnpackedBytes
	}
	maxTotalFiles := sourceLimits.Limits.MaxFiles
	if maxTotalFiles <= 0 {
		maxTotalFiles = projectbundle.HostedLimits().MaxFiles
	}

	var localControlPlaneFiles int64
	var localControlPlaneBytes int64
	for _, fe := range rawIdx.ControlPlane {
		localControlPlaneFiles++
		localControlPlaneBytes += fe.Size
	}

	// Memoize credential lookups per (lower(owner), lower(repo)) within this
	// resolution batch so shared repos only mint/lookup once.
	var credMu sync.Mutex
	credCache := make(map[string]githubfetch.Credential)
	credFor := func(c context.Context, owner, repo string) githubfetch.Credential {
		key := strings.ToLower(owner) + "/" + strings.ToLower(repo)
		credMu.Lock()
		if existing, ok := credCache[key]; ok {
			credMu.Unlock()
			return existing
		}
		credMu.Unlock()

		cred := githubfetch.Credential{Scope: githubfetch.AnonScope, Kind: githubfetch.CredAnonymous}
		if opts.CredentialFor != nil {
			cred = opts.CredentialFor(c, owner, repo)
		}

		credMu.Lock()
		credCache[key] = cred
		credMu.Unlock()
		return cred
	}

	mapErr := func(slug, normalizedURI string, err error) error {
		if opts.MapFetchError != nil {
			return opts.MapFetchError(slug, normalizedURI, err)
		}
		return fmt.Errorf("template %q (%s): %w", slug, normalizedURI, err)
	}

	// ── Stage 1: Coalesce ResolveRef per (owner, repo, ref / RefAmbiguous) ──
	type refGroup struct {
		src             githubfetch.Source
		firstSlug       string
		firstNormalized string
		items           []*uriItem
	}
	refGroupsByKey := make(map[string]*refGroup)
	var refGroups []*refGroup

	for _, it := range items {
		src := it.parsed.Source
		if len(src.RefAmbiguous) == 0 && githubfetch.IsFullCommitSHA(src.Ref) {
			// Full 40-hex commit SHA: skip ResolveRef completely (zero network calls).
			it.commitSHA = src.Ref
			it.resolvedPath = strings.Trim(src.Path, "/")
			continue
		}
		var gKey string
		if len(src.RefAmbiguous) > 0 {
			gKey = strings.ToLower(src.Owner) + "/" + strings.ToLower(src.Repo) + "\x00amb\x00" + strings.Join(src.RefAmbiguous, "/")
		} else {
			gKey = strings.ToLower(src.Owner) + "/" + strings.ToLower(src.Repo) + "\x00ref\x00" + src.Ref
		}
		g, ok := refGroupsByKey[gKey]
		if !ok {
			g = &refGroup{
				src:             src,
				firstSlug:       it.slug,
				firstNormalized: it.parsed.Normalized,
			}
			refGroupsByKey[gKey] = g
			refGroups = append(refGroups, g)
		}
		g.items = append(g.items, it)
	}

	if len(refGroups) > 0 {
		resolveCtx, resolveCancel := context.WithCancel(ctx)
		defer resolveCancel()

		sem := make(chan struct{}, concurrency)
		var (
			wg       sync.WaitGroup
			errMu    sync.Mutex
			firstErr error
		)
		setErr := func(err error) {
			errMu.Lock()
			if firstErr == nil {
				firstErr = err
				resolveCancel()
			}
			errMu.Unlock()
		}

		for _, g := range refGroups {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-resolveCtx.Done():
					return
				}

				cred := credFor(resolveCtx, g.src.Owner, g.src.Repo)
				res, resolvedSrc, err := opts.Client.ResolveRef(resolveCtx, g.src, cred)
				if err != nil {
					setErr(mapErr(g.firstSlug, g.firstNormalized, err))
					return
				}
				if !appsnapshot.IsValidCommitSHA(res.CommitSHA) {
					setErr(fmt.Errorf("template %q (%s): resolved commit SHA is invalid", g.firstSlug, g.firstNormalized))
					return
				}
				if len(g.src.RefAmbiguous) > 0 {
					disambPath := strings.Trim(resolvedSrc.Path, "/")
					if disambPath == "" {
						setErr(fmt.Errorf("template %q (%s): URI resolved to repository root rather than a template folder", g.firstSlug, g.firstNormalized))
						return
					}
					for _, it := range g.items {
						it.commitSHA = res.CommitSHA
						it.resolvedPath = disambPath
					}
				} else {
					for _, it := range g.items {
						it.commitSHA = res.CommitSHA
						it.resolvedPath = strings.Trim(it.parsed.Source.Path, "/")
					}
				}
			}()
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
	}

	// ── Stage 2: Deduplicate fetches by canonical (owner, repo, commitSHA, path) ──
	type fetchTask struct {
		key             string
		owner           string
		repo            string
		commitSHA       string
		relPath         string
		firstSlug       string
		firstNormalized string
		destDir         string
		contentHash     string
		fileCount       int
		totalBytes      int64
	}
	tasksByKey := make(map[string]*fetchTask)
	var tasks []*fetchTask

	for _, it := range items {
		fKey := projectbundle.CanonicalTemplateURIKey(it.parsed.Source.Owner, it.parsed.Source.Repo, it.commitSHA, it.resolvedPath)
		it.fetchKey = fKey
		if _, exists := tasksByKey[fKey]; !exists {
			t := &fetchTask{
				key:             fKey,
				owner:           it.parsed.Source.Owner,
				repo:            it.parsed.Source.Repo,
				commitSHA:       it.commitSHA,
				relPath:         it.resolvedPath,
				firstSlug:       it.slug,
				firstNormalized: it.parsed.Normalized,
			}
			tasksByKey[fKey] = t
			tasks = append(tasks, t)
		}
	}

	if len(tasks) > MaxExternalTemplateURIs {
		return nil, fmt.Errorf("manifest resolves to %d distinct external template fetches (maximum %d)",
			len(tasks), MaxExternalTemplateURIs)
	}

	fetchBaseDir, err := os.MkdirTemp("", "scion-uri-tmpl-fetch-*")
	if err != nil {
		return nil, fmt.Errorf("create template fetch temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(fetchBaseDir) }()

	{
		fetchCtx, fetchCancel := context.WithCancel(ctx)
		defer fetchCancel()

		sem := make(chan struct{}, concurrency)
		var (
			wg              sync.WaitGroup
			errMu           sync.Mutex
			firstErr        error
			cumulativeFiles atomic.Int64
			cumulativeBytes atomic.Int64
		)
		cumulativeFiles.Store(localControlPlaneFiles)
		cumulativeBytes.Store(localControlPlaneBytes)
		setErr := func(err error) {
			errMu.Lock()
			if firstErr == nil {
				firstErr = err
				fetchCancel()
			}
			errMu.Unlock()
		}

		for i, task := range tasks {
			task := task
			destDir := filepath.Join(fetchBaseDir, fmt.Sprintf("t-%d", i))
			if err := os.Mkdir(destDir, 0o700); err != nil {
				setErr(fmt.Errorf("create fetch dir for template %q: %w", task.firstSlug, err))
				break
			}
			task.destDir = destDir

			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-fetchCtx.Done():
					return
				}

				cred := credFor(fetchCtx, task.owner, task.repo)
				root, err := os.OpenRoot(task.destDir)
				if err != nil {
					setErr(fmt.Errorf("open fetch dir for template %q: %w", task.firstSlug, err))
					return
				}
				pinnedSrc := githubfetch.Source{
					Owner: task.owner,
					Repo:  task.repo,
					Ref:   task.commitSHA,
					Path:  task.relPath,
				}
				_, fetchErr := opts.Client.FetchFolder(fetchCtx, pinnedSrc, cred, root, fetchLimits)
				closeErr := root.Close()
				if fetchErr != nil {
					setErr(mapErr(task.firstSlug, task.firstNormalized, fetchErr))
					return
				}
				if closeErr != nil {
					setErr(fmt.Errorf("close fetch dir for template %q: %w", task.firstSlug, closeErr))
					return
				}

				contentHash, fileCount, totalBytes, valErr := validateAndHashFetchedTemplate(task.destDir, maxTemplateFileBytes)
				if valErr != nil {
					setErr(fmt.Errorf("template %q (%s): %w", task.firstSlug, task.firstNormalized, valErr))
					return
				}
				if cumulativeFiles.Add(int64(fileCount)) > int64(maxTotalFiles) {
					setErr(fmt.Errorf("external templates exceed maximum control-plane file count (%d): %w", maxTotalFiles, config.ErrRemoteFetchLimit))
					return
				}
				if cumulativeBytes.Add(totalBytes) > maxTotalBytes {
					setErr(fmt.Errorf("external templates exceed maximum control-plane size (%d bytes): %w", maxTotalBytes, config.ErrRemoteFetchLimit))
					return
				}
				task.contentHash = contentHash
				task.fileCount = fileCount
				task.totalBytes = totalBytes
			}()
		}
		wg.Wait()
		if firstErr != nil {
			return nil, firstErr
		}
	}

	// Verify aggregate staged file count and byte budget across all manifest
	// entries (accounting for duplicate-URI fan-out) before creating stagedDir
	// or copying any files.
	stagedFiles := localControlPlaneFiles
	stagedBytes := localControlPlaneBytes
	for _, it := range items {
		task := tasksByKey[it.fetchKey]
		stagedFiles += int64(task.fileCount)
		if stagedFiles > int64(maxTotalFiles) {
			return nil, fmt.Errorf("staged external templates exceed maximum control-plane file count (%d): %w", maxTotalFiles, config.ErrRemoteFetchLimit)
		}
		stagedBytes += task.totalBytes
		if stagedBytes > maxTotalBytes {
			return nil, fmt.Errorf("staged external templates exceed maximum control-plane size (%d bytes): %w", maxTotalBytes, config.ErrRemoteFetchLimit)
		}
	}

	// ── Stage 3: Materialize combined tree into a fresh Hub staging temp dir ──
	stagedDir, err := os.MkdirTemp("", "scion-app-stage-*")
	if err != nil {
		return nil, fmt.Errorf("create application staging dir: %w", err)
	}
	cleanupStaged := func() { _ = os.RemoveAll(stagedDir) }

	if err := copyAppTreeRegularFiles(appDir, stagedDir); err != nil {
		cleanupStaged()
		return nil, fmt.Errorf("stage application source tree: %w", err)
	}

	for _, it := range items {
		task := tasksByKey[it.fetchKey]
		targetSubdir := path.Join("templates", it.slug)
		if err := copyDirIntoRootSubdir(task.destDir, stagedDir, targetSubdir); err != nil {
			cleanupStaged()
			return nil, fmt.Errorf("stage resolved template %q: %w", it.slug, err)
		}
	}

	// Re-read the materialized tree through projectbundle so aggregate
	// Hosted/Workstation control-plane file count & byte caps are enforced
	// across ALL local + external templates combined.
	stagedBundle, stagedIdx, err := projectbundle.ReadSourceDirWithOptions(
		stagedDir,
		sourceLimits,
		projectbundle.SourceReadOptions{MaterializedURITemplates: true},
	)
	if err != nil {
		cleanupStaged()
		return nil, err
	}

	resolved := make([]appsnapshot.ResolvedTemplate, 0, len(items))
	for _, it := range items {
		task := tasksByKey[it.fetchKey]
		resolved = append(resolved, appsnapshot.ResolvedTemplate{
			Slug:        it.slug,
			URI:         it.parsed.Normalized,
			Commit:      it.commitSHA,
			ContentHash: task.contentHash,
		})
	}
	sort.Slice(resolved, func(i, j int) bool {
		return resolved[i].Slug < resolved[j].Slug
	})

	return &StageURITemplatesResult{
		Bundle:            stagedBundle,
		Index:             stagedIdx,
		ResolvedTemplates: resolved,
		Cleanup: func() {
			_ = stagedBundle.Close()
			_ = os.RemoveAll(stagedDir)
		},
	}, nil
}

// validateAndHashFetchedTemplate walks dir through an *os.Root, enforcing
// projectbundle per-template limits (regular files only, no symlinks/hardlinks,
// no .git segments, <= maxFileBytes per file, >= 1 file) and returns a
// deterministic "sha256:<hex>" content hash, regular file count, and total
// regular file byte size.
func validateAndHashFetchedTemplate(dir string, maxFileBytes int64) (string, int, int64, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", 0, 0, fmt.Errorf("open fetched template dir: %w", err)
	}
	defer func() { _ = root.Close() }()

	type hashedFile struct {
		rel  string
		mode string
		sum  string
	}
	var (
		files      []hashedFile
		totalBytes int64
	)

	walkErr := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		for _, seg := range strings.Split(p, "/") {
			if strings.EqualFold(seg, ".git") {
				return fmt.Errorf("external template must not contain .git path %q", p)
			}
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("external template must not contain symlink %q", p)
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("external template contains non-regular file %q", p)
		}
		f, info, openErr := rootopen.OpenRegularForRead(root, p, nil)
		if openErr != nil {
			return fmt.Errorf("open fetched file %q: %w", p, openErr)
		}
		h := sha256.New()
		n, copyErr := io.Copy(h, io.LimitReader(f, maxFileBytes+1))
		_ = f.Close()
		if copyErr != nil {
			return fmt.Errorf("read fetched file %q: %w", p, copyErr)
		}
		if n > maxFileBytes {
			return fmt.Errorf("file %q exceeds maximum template file size (%d bytes)", p, maxFileBytes)
		}
		totalBytes += n
		modeStr := "0644"
		if projectbundle.NormalizeMode(info.Mode()) == 0o755 {
			modeStr = "0755"
		}
		files = append(files, hashedFile{
			rel:  p,
			mode: modeStr,
			sum:  hex.EncodeToString(h.Sum(nil)),
		})
		return nil
	})
	if walkErr != nil {
		return "", 0, 0, walkErr
	}
	if len(files) == 0 {
		return "", 0, 0, errors.New("external template folder contains no files")
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].rel < files[j].rel
	})
	th := sha256.New()
	for _, f := range files {
		_, _ = io.WriteString(th, f.rel)
		_, _ = th.Write([]byte{0})
		_, _ = io.WriteString(th, f.mode)
		_, _ = th.Write([]byte{0})
		_, _ = io.WriteString(th, f.sum)
		_, _ = th.Write([]byte{'\n'})
	}
	return "sha256:" + hex.EncodeToString(th.Sum(nil)), len(files), totalBytes, nil
}

// copyAppTreeRegularFiles copies all regular files from srcDir (skipping .git/)
// into dstDir using confined *os.Root handles without mutating srcDir or
// creating hardlinks/symlinks.
func copyAppTreeRegularFiles(srcDir, dstDir string) error {
	return copyDirIntoRootSubdir(srcDir, dstDir, "")
}

// copyDirIntoRootSubdir copies all regular files from srcDir (skipping .git/)
// into dstDir/subdir (or dstDir when subdir is "") using confined *os.Root
// handles.
func copyDirIntoRootSubdir(srcDir, dstDir, subdir string) error {
	srcRoot, err := os.OpenRoot(srcDir)
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()

	dstRoot, err := os.OpenRoot(dstDir)
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()

	return fs.WalkDir(srcRoot.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		if d.IsDir() {
			if subdir == "" && p == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
			return fmt.Errorf("non-regular file %q in source tree", p)
		}

		dstRel := p
		if subdir != "" {
			dstRel = path.Join(subdir, p)
		}
		if dir := path.Dir(dstRel); dir != "." && dir != "" {
			if err := dstRoot.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}

		in, info, err := rootopen.OpenRegularForRead(srcRoot, p, nil)
		if err != nil {
			return err
		}
		mode := projectbundle.NormalizeMode(info.Mode())
		out, err := dstRoot.OpenFile(dstRel, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
		if err != nil {
			_ = in.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		closeInErr := in.Close()
		closeOutErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeInErr != nil {
			return closeInErr
		}
		return closeOutErr
	})
}
