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

package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
)

// LocalStorage implements Storage using the local filesystem.
// This is primarily used for development and testing.
type LocalStorage struct {
	config   Config
	basePath string
}

// NewLocal creates a new local filesystem storage client.
func NewLocal(cfg Config) (*LocalStorage, error) {
	basePath := cfg.LocalPath
	if basePath == "" {
		basePath = filepath.Join(os.TempDir(), "scion-storage")
	}

	// Ensure the base path exists
	if err := os.MkdirAll(basePath, 0755); err != nil {
		return nil, fmt.Errorf("failed to create storage directory: %w", err)
	}

	// Create a subdirectory for the "bucket"
	bucketPath := filepath.Join(basePath, cfg.Bucket)
	if err := os.MkdirAll(bucketPath, 0755); err != nil {
		return nil, fmt.Errorf("failed to create bucket directory: %w", err)
	}

	return &LocalStorage{
		config:   cfg,
		basePath: bucketPath,
	}, nil
}

// Bucket returns the bucket name.
func (s *LocalStorage) Bucket() string {
	return s.config.Bucket
}

// Provider returns the storage provider type.
func (s *LocalStorage) Provider() Provider {
	return ProviderLocal
}

// fullPath returns the full filesystem path for an object.
func (s *LocalStorage) fullPath(objectPath string) string {
	objectPath = strings.TrimPrefix(objectPath, "/")
	return filepath.Join(s.basePath, filepath.FromSlash(objectPath))
}

// ObjectFSPath returns the absolute on-disk path that backs the given object
// path. Existence is not verified. This lets callers co-located with a local
// backend read a resource directly from disk instead of downloading it through
// the signed-URL/HTTP data path.
func (s *LocalStorage) ObjectFSPath(objectPath string) string {
	return s.fullPath(objectPath)
}

// GenerateSignedURL creates a "signed URL" for object access.
// For local storage, this returns a file:// URL that's valid immediately.
// This is primarily for testing the signed URL flow.
func (s *LocalStorage) GenerateSignedURL(ctx context.Context, objectPath string, opts SignedURLOptions) (*SignedURL, error) {
	if objectPath == "" {
		return nil, ErrInvalidPath
	}

	fullPath := s.fullPath(objectPath)

	// For local storage, we just return a file:// URL
	// In a real scenario, this would be used for testing only
	expires := opts.Expires
	if expires == 0 {
		expires = 15 * time.Minute
	}

	return &SignedURL{
		URL:     "file://" + fullPath,
		Method:  opts.Method,
		Expires: time.Now().Add(expires),
	}, nil
}

// Upload uploads data to the specified path.
func (s *LocalStorage) Upload(ctx context.Context, objectPath string, reader io.Reader, opts UploadOptions) (*Object, error) {
	if objectPath == "" {
		return nil, ErrInvalidPath
	}

	fullPath := s.fullPath(objectPath)

	// Ensure parent directory exists
	if err := mkdirAllSynced(filepath.Dir(fullPath)); err != nil {
		return nil, fmt.Errorf("failed to create directory: %w", err)
	}

	// Write to a temporary file beside the target and move it into place once
	// complete, so a reader never sees a partial file and a failed or
	// interrupted write leaves any existing content in place.
	hash := sha256.New()
	var (
		size int64
		info os.FileInfo
		err  error
	)
	if opts.IfGenerationMatch != nil {
		if *opts.IfGenerationMatch != 0 {
			return nil, fmt.Errorf("local storage only supports IfGenerationMatch=0, got %d", *opts.IfGenerationMatch)
		}
		size, info, err = writeFileAtomicCreateOnly(fullPath, io.TeeReader(reader, hash))
	} else {
		size, info, err = writeFileAtomic(fullPath, io.TeeReader(reader, hash))
	}
	if err != nil {
		return nil, err
	}

	etag := hex.EncodeToString(hash.Sum(nil))

	return &Object{
		Name:        objectPath,
		Size:        size,
		ContentType: opts.ContentType,
		ETag:        etag,
		Created:     info.ModTime(),
		Updated:     info.ModTime(),
		Metadata:    opts.Metadata,
	}, nil
}

// Download downloads data from the specified path.
func (s *LocalStorage) Download(ctx context.Context, objectPath string) (io.ReadCloser, *Object, error) {
	if objectPath == "" {
		return nil, nil, ErrInvalidPath
	}

	fullPath := s.fullPath(objectPath)

	file, err := os.Open(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, fmt.Errorf("failed to open file: %w", err)
	}

	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, fmt.Errorf("failed to stat file: %w", err)
	}

	return file, &Object{
		Name:    objectPath,
		Size:    info.Size(),
		Created: info.ModTime(),
		Updated: info.ModTime(),
	}, nil
}

// Delete deletes the object at the specified path.
func (s *LocalStorage) Delete(ctx context.Context, objectPath string) error {
	if objectPath == "" {
		return ErrInvalidPath
	}

	fullPath := s.fullPath(objectPath)

	if err := os.Remove(fullPath); err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return fmt.Errorf("failed to delete file: %w", err)
	}

	return nil
}

// DeletePrefix deletes all objects with the given prefix.
func (s *LocalStorage) DeletePrefix(ctx context.Context, prefix string) error {
	if prefix == "" {
		return ErrInvalidPath
	}

	prefixPath := s.fullPath(prefix)

	// Remove the entire directory tree
	if err := os.RemoveAll(prefixPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to delete prefix: %w", err)
	}

	return nil
}

// listReadDir reads directory entries for LocalStorage.List; tests may wrap it
// to observe directory scan counts.
var listReadDir = os.ReadDir

// listEntryInfo stats a directory entry for LocalStorage.List; tests may wrap
// it to observe stat counts.
var listEntryInfo = func(e os.DirEntry) (os.FileInfo, error) { return e.Info() }

type listDirEntry struct {
	entry   os.DirEntry
	sortKey string // entry.Name() + "/" for directories, entry.Name() for files
	isDir   bool
}

type listDirFrame struct {
	fsPath  string
	relPref string // slash-separated path relative to basePath, "" or ending with "/"
	entries []listDirEntry
	idx     int
}

// listSeekKey returns the first-segment lower bound within a directory at
// relPref that entries must satisfy to match normPrefix or reach startOffset.
func listSeekKey(relPref, normPrefix, startOffset string) string {
	var seek string
	for _, bound := range [2]string{normPrefix, startOffset} {
		if bound == "" || !strings.HasPrefix(bound, relPref) {
			continue
		}
		rem := bound[len(relPref):]
		if rem == "" {
			continue
		}
		if slash := strings.IndexByte(rem, '/'); slash >= 0 {
			rem = rem[:slash+1]
		}
		if rem > seek {
			seek = rem
		}
	}
	return seek
}

// readListDirFrame reads fsPath, sorts its entries in strict UTF-8 full-path
// order (appending "/" to directory names so e.g. "x-y/" and "x.jsonl/" sort
// before "x/"), and positions idx at the first entry that can match normPrefix
// and startOffset. Returns ok=false if the directory does not exist or has no
// entries at or after the seek position.
func readListDirFrame(fsPath, relPref, normPrefix, startOffset string) (listDirFrame, bool, error) {
	raw, err := listReadDir(fsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return listDirFrame{}, false, nil
		}
		return listDirFrame{}, false, err
	}

	entries := make([]listDirEntry, 0, len(raw))
	for _, de := range raw {
		isDir := de.IsDir()
		name := de.Name()
		// Skip temporary files of uploads in progress (or stranded by a crash).
		if !isDir && strings.HasPrefix(name, UploadTempPrefix) {
			continue
		}
		sk := name
		if isDir {
			sk = name + "/"
		}
		entries = append(entries, listDirEntry{
			entry:   de,
			sortKey: sk,
			isDir:   isDir,
		})
	}
	if len(entries) == 0 {
		return listDirFrame{}, false, nil
	}

	// Sort by sortKey so directory subtrees are visited in strict UTF-8
	// lexicographic full-path order (GCS order). Because no entry name contains
	// "/", sortKey(a) < sortKey(b) guarantees every key under a sorts strictly
	// before every key under b.
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].sortKey < entries[j].sortKey
	})

	idx := 0
	if seek := listSeekKey(relPref, normPrefix, startOffset); seek != "" {
		idx = sort.Search(len(entries), func(i int) bool {
			return entries[i].sortKey >= seek
		})
	}
	if idx >= len(entries) {
		return listDirFrame{}, false, nil
	}

	return listDirFrame{
		fsPath:  fsPath,
		relPref: relPref,
		entries: entries,
		idx:     idx,
	}, true, nil
}

// List lists objects matching the given options in true UTF-8 lexicographic
// full-path order (matching GCS), seeking directly to StartOffset and stopping
// as soon as MaxResults+1 matching entries are found.
func (s *LocalStorage) List(ctx context.Context, opts ListOptions) (*ListResult, error) {
	normPrefix := strings.TrimPrefix(opts.Prefix, "/")
	walkRoot := s.basePath
	if normPrefix != "" {
		candidate := s.fullPath(normPrefix)
		// Only root the walk inside candidate when the prefix ends with "/"
		// (an explicit directory prefix). Without a trailing slash, GCS matches
		// sibling names such as "a/bc" alongside "a/b/*", so walk the parent.
		if strings.HasSuffix(normPrefix, "/") {
			if info, err := os.Stat(candidate); err == nil && info.IsDir() {
				walkRoot = candidate
			} else {
				walkRoot = filepath.Dir(candidate)
			}
		} else {
			walkRoot = filepath.Dir(candidate)
		}
	}

	rootRelPref := ""
	if walkRoot != s.basePath {
		if rel, err := filepath.Rel(s.basePath, walkRoot); err == nil && rel != "." {
			rootRelPref = filepath.ToSlash(rel) + "/"
		}
	}

	rootFrame, ok, err := readListDirFrame(walkRoot, rootRelPref, normPrefix, opts.StartOffset)
	if err != nil {
		if walkRoot != s.basePath {
			if info, statErr := os.Stat(walkRoot); statErr == nil && !info.IsDir() {
				return &ListResult{}, nil
			}
		}
		return nil, fmt.Errorf("failed to list objects: %w", err)
	}

	result := &ListResult{}
	if !ok {
		return result, nil
	}

	stack := []listDirFrame{rootFrame}
	count := 0

	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		top := &stack[len(stack)-1]
		if top.idx >= len(top.entries) {
			stack = stack[:len(stack)-1]
			continue
		}

		item := top.entries[top.idx]
		top.idx++

		fullKey := top.relPref + item.sortKey

		if normPrefix != "" && !strings.HasPrefix(fullKey, normPrefix) && !strings.HasPrefix(normPrefix, fullKey) {
			if fullKey > normPrefix {
				// Remaining entries in this directory are strictly greater than
				// normPrefix and cannot match it.
				stack = stack[:len(stack)-1]
			}
			continue
		}

		if item.isDir {
			if opts.StartOffset != "" && fullKey < opts.StartOffset && !strings.HasPrefix(opts.StartOffset, fullKey) {
				continue
			}

			// Handle delimiter (directory listing).
			if opts.Delimiter != "" {
				if normPrefix == "" || strings.HasPrefix(fullKey, normPrefix) {
					if opts.StartOffset != "" && fullKey < opts.StartOffset {
						continue
					}
					if opts.MaxResults > 0 && count >= opts.MaxResults {
						result.NextOffset = fullKey
						return result, nil
					}
					result.Prefixes = append(result.Prefixes, fullKey)
					count++
					continue
				}
				// fullKey is a proper ancestor of normPrefix: descend.
			}

			childPath := filepath.Join(top.fsPath, item.entry.Name())
			frame, childOK, err := readListDirFrame(childPath, fullKey, normPrefix, opts.StartOffset)
			if err != nil {
				return nil, fmt.Errorf("failed to list objects: %w", err)
			}
			if childOK {
				stack = append(stack, frame)
			}
			continue
		}

		if normPrefix != "" && !strings.HasPrefix(fullKey, normPrefix) {
			continue
		}
		if opts.StartOffset != "" && fullKey < opts.StartOffset {
			continue
		}

		if opts.MaxResults > 0 && count >= opts.MaxResults {
			result.NextOffset = fullKey
			return result, nil
		}

		info, err := listEntryInfo(item.entry)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("failed to list objects: %w", err)
		}

		result.Objects = append(result.Objects, Object{
			Name:    fullKey,
			Size:    info.Size(),
			Created: info.ModTime(),
			Updated: info.ModTime(),
		})
		count++
	}

	return result, nil
}

// Exists checks if an object exists.
func (s *LocalStorage) Exists(ctx context.Context, objectPath string) (bool, error) {
	if objectPath == "" {
		return false, ErrInvalidPath
	}

	fullPath := s.fullPath(objectPath)
	_, err := os.Stat(fullPath)

	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to stat file: %w", err)
	}

	return true, nil
}

// GetObject returns object metadata without downloading content.
func (s *LocalStorage) GetObject(ctx context.Context, objectPath string) (*Object, error) {
	if objectPath == "" {
		return nil, ErrInvalidPath
	}

	fullPath := s.fullPath(objectPath)
	info, err := os.Stat(fullPath)

	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to stat file: %w", err)
	}

	return &Object{
		Name:    objectPath,
		Size:    info.Size(),
		Created: info.ModTime(),
		Updated: info.ModTime(),
	}, nil
}

// Copy copies an object from src to dst.
func (s *LocalStorage) Copy(ctx context.Context, srcPath, dstPath string) (*Object, error) {
	if srcPath == "" || dstPath == "" {
		return nil, ErrInvalidPath
	}

	srcFullPath := s.fullPath(srcPath)
	dstFullPath := s.fullPath(dstPath)

	// Open source file
	src, err := os.Open(srcFullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to open source file: %w", err)
	}
	defer func() { _ = src.Close() }()

	// Ensure destination directory exists
	if err := mkdirAllSynced(filepath.Dir(dstFullPath)); err != nil {
		return nil, fmt.Errorf("failed to create destination directory: %w", err)
	}

	// Copy through a temporary file and rename it over the destination.
	size, info, err := writeFileAtomic(dstFullPath, src)
	if err != nil {
		return nil, err
	}

	return &Object{
		Name:    dstPath,
		Size:    size,
		Created: info.ModTime(),
		Updated: info.ModTime(),
	}, nil
}

// Compose implements Composer by streaming srcs in order into a temporary file
// beside dst and atomically renaming it into place.
func (s *LocalStorage) Compose(ctx context.Context, dst string, srcs []string, opts UploadOptions) (*Object, error) {
	if dst == "" || len(srcs) == 0 {
		return nil, ErrInvalidPath
	}
	dstClean := strings.TrimPrefix(dst, "/")
	if dstClean == "" {
		return nil, ErrInvalidPath
	}
	srcPaths := make([]string, len(srcs))
	for i, src := range srcs {
		srcClean := strings.TrimPrefix(src, "/")
		if srcClean == "" {
			return nil, ErrInvalidPath
		}
		srcPaths[i] = s.fullPath(srcClean)
	}

	dstFullPath := s.fullPath(dstClean)
	dir := filepath.Dir(dstFullPath)
	if err := mkdirAllSynced(dir); err != nil {
		return nil, fmt.Errorf("failed to create destination directory: %w", err)
	}

	tmp, tmpName, err := createTemp(dir, UploadTempPrefix+filepath.Base(dstFullPath)+"-")
	if err != nil {
		return nil, fmt.Errorf("failed to create compose temp file: %w", err)
	}
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	hash := sha256.New()
	mw := io.MultiWriter(tmp, hash)
	buf := make([]byte, 64*1024)
	var totalSize int64

	for _, srcFull := range srcPaths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := copyFileToWriter(ctx, srcFull, mw, buf)
		if err != nil {
			return nil, err
		}
		totalSize += n
	}

	if err := tmp.Sync(); err != nil {
		return nil, fmt.Errorf("failed to sync composed file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("failed to close composed file: %w", err)
	}
	if err := os.Rename(tmpName, dstFullPath); err != nil {
		_ = os.Remove(tmpName)
		done = true
		return nil, fmt.Errorf("failed to move composed file into place: %w", err)
	}
	done = true
	if err := syncDir(dir); err != nil {
		return nil, fmt.Errorf("failed to sync directory: %w", err)
	}
	info, err := os.Stat(dstFullPath)
	if err != nil {
		return nil, fmt.Errorf("failed to stat composed file: %w", err)
	}

	return &Object{
		Name:        dstClean,
		Size:        totalSize,
		ContentType: opts.ContentType,
		ETag:        hex.EncodeToString(hash.Sum(nil)),
		Created:     info.ModTime(),
		Updated:     info.ModTime(),
		Metadata:    opts.Metadata,
	}, nil
}

func copyFileToWriter(ctx context.Context, path string, w io.Writer, buf []byte) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, ErrNotFound
		}
		return 0, fmt.Errorf("failed to open compose source: %w", err)
	}
	defer func() { _ = f.Close() }()

	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		nr, rerr := f.Read(buf)
		if nr > 0 {
			nw, werr := w.Write(buf[:nr])
			total += int64(nw)
			if werr != nil {
				return total, fmt.Errorf("failed to write composed data: %w", werr)
			}
			if nw != nr {
				return total, io.ErrShortWrite
			}
		}
		if rerr == io.EOF {
			return total, nil
		}
		if rerr != nil {
			return total, fmt.Errorf("failed to read compose source: %w", rerr)
		}
	}
}

// Close releases any resources held by the storage client.
func (s *LocalStorage) Close() error {
	// Nothing to close for local storage
	return nil
}

// Ensure LocalStorage implements Storage and Composer interfaces.
var (
	_ Storage  = (*LocalStorage)(nil)
	_ Composer = (*LocalStorage)(nil)
)

// UploadTempPrefix starts the name of the temporary file an upload writes
// before renaming it over its target. Such files are never listed, and
// RemoveStaleTemps deletes the ones a crash left behind.
const UploadTempPrefix = ".scion-upload-"

// writeFileAtomic writes r to a temporary file in path's directory, syncs
// it, renames it over path and syncs the directory, so the new content is
// durable once it returns. On any error the temporary file is removed and
// path is left as it was. The file is created with mode 0666 less the
// umask, as os.Create would.
func writeFileAtomic(path string, r io.Reader) (int64, os.FileInfo, error) {
	dir := filepath.Dir(path)
	tmp, tmpName, err := createTemp(dir, UploadTempPrefix+filepath.Base(path)+"-")
	if err != nil {
		return 0, nil, fmt.Errorf("failed to create file: %w", err)
	}
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	size, err := io.Copy(tmp, r)
	if err != nil {
		return 0, nil, fmt.Errorf("failed to write data: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return 0, nil, fmt.Errorf("failed to sync file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return 0, nil, fmt.Errorf("failed to close file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		done = true
		return 0, nil, fmt.Errorf("failed to move file into place: %w", err)
	}
	done = true
	if err := syncDir(dir); err != nil {
		return 0, nil, fmt.Errorf("failed to sync directory: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, nil, fmt.Errorf("failed to stat file: %w", err)
	}
	return size, info, nil
}

// writeFileAtomicCreateOnly writes r to a temporary file in path's directory,
// syncs it, and atomically hard-links it to path so an existing file is never
// overwritten. Returns ErrPreconditionFailed if path already exists.
func writeFileAtomicCreateOnly(path string, r io.Reader) (int64, os.FileInfo, error) {
	dir := filepath.Dir(path)
	tmp, tmpName, err := createTemp(dir, UploadTempPrefix+filepath.Base(path)+"-")
	if err != nil {
		return 0, nil, fmt.Errorf("failed to create file: %w", err)
	}
	defer func() {
		_ = os.Remove(tmpName)
	}()
	size, err := io.Copy(tmp, r)
	if err != nil {
		_ = tmp.Close()
		return 0, nil, fmt.Errorf("failed to write data: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, nil, fmt.Errorf("failed to sync file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return 0, nil, fmt.Errorf("failed to close file: %w", err)
	}
	if err := os.Link(tmpName, path); err != nil {
		if os.IsExist(err) {
			return 0, nil, ErrPreconditionFailed
		}
		return 0, nil, fmt.Errorf("failed to link file into place: %w", err)
	}
	if err := syncDir(dir); err != nil {
		return 0, nil, fmt.Errorf("failed to sync directory: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, nil, fmt.Errorf("failed to stat file: %w", err)
	}
	return size, info, nil
}

// createTemp creates a new file in dir named prefix followed by random
// hex, with mode 0666 less the umask (os.CreateTemp would use 0600).
func createTemp(dir, prefix string) (*os.File, string, error) {
	for range 10 {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, "", err
		}
		name := filepath.Join(dir, prefix+hex.EncodeToString(b[:]))
		f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
		if os.IsExist(err) {
			continue
		}
		return f, name, err
	}
	return nil, "", errors.New("could not create a unique temporary file")
}

// syncDirHook, when set (by tests), is called with each directory synced.
var syncDirHook func(dir string)

// dirSync syncs an open directory; tests replace it to inject results.
var dirSync = func(d *os.File) error { return d.Sync() }

// syncDir fsyncs a directory, so a rename or a new entry in it is
// durable. Windows cannot sync a directory and is skipped. A file system
// that does not support syncing a directory (see syncUnsupported) is not
// an error; any other failure is.
func syncDir(dir string) error {
	if syncDirHook != nil {
		syncDirHook(dir)
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	if err := dirSync(d); err != nil && !syncUnsupported(err) {
		return err
	}
	return nil
}

// syncUnsupported reports whether a directory sync failed only because the
// file system does not support it: EINVAL (Linux, for file systems without
// directory fsync), ENOTSUP and EOPNOTSUPP (distinct values on macOS and
// the BSDs, for example on network mounts; the same value on Linux).
func syncUnsupported(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP)
}

// mkdirAllSynced is os.MkdirAll that also syncs the parent of each
// directory it creates, so the new directories are durable.
func mkdirAllSynced(dir string) error {
	var created []string
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); err == nil {
			break
		}
		created = append(created, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for i := len(created) - 1; i >= 0; i-- {
		if err := syncDir(filepath.Dir(created[i])); err != nil {
			return err
		}
	}
	return nil
}

// TempCleaner is implemented by providers whose writes leave temporary
// files a crash can strand (local storage).
type TempCleaner interface {
	// RemoveStaleTemps deletes the temporary upload files under prefix
	// last modified before olderThan ago, and returns how many it deleted.
	RemoveStaleTemps(ctx context.Context, prefix string, olderThan time.Duration) (int, error)
}

// RemoveStaleTemps implements TempCleaner.
func (s *LocalStorage) RemoveStaleTemps(ctx context.Context, prefix string, olderThan time.Duration) (int, error) {
	root := s.fullPath(prefix)
	cutoff := time.Now().Add(-olderThan)
	n := 0
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if info.IsDir() || !strings.HasPrefix(info.Name(), UploadTempPrefix) || !info.ModTime().Before(cutoff) {
			return nil
		}
		if err := os.Remove(p); err == nil {
			n++
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		return n, fmt.Errorf("failed to remove stale temporary files: %w", err)
	}
	return n, nil
}
