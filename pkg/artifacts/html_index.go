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

package artifacts

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	xhtml "golang.org/x/net/html"
	"golang.org/x/sync/singleflight"

	"github.com/GoogleCloudPlatform/scion/pkg/util/plaintext"
)

const (
	// HTMLReviewIndexFile is the public target index path at the root of an
	// HTML artifact bundle.
	HTMLReviewIndexFile = "scion-review.json"

	// HTMLReviewIndexSchemaVersion is the supported schemaVersion for
	// scion-review.json.
	HTMLReviewIndexSchemaVersion = 1

	// MaxHTMLReviewIndexBytes caps scion-review.json size (128 KiB).
	MaxHTMLReviewIndexBytes = 128 << 10

	// MaxHTMLReviewTargets caps the number of declared targets in one index.
	MaxHTMLReviewTargets = 1000

	// MaxHTMLReviewLabelRunes caps a target label length in Unicode scalars.
	MaxHTMLReviewLabelRunes = 120

	// maxHTMLReviewParseFileBytes caps per-HTML-file bytes scanned by the
	// bounded HTML tokenizer when validating static data-review-id declarations.
	maxHTMLReviewParseFileBytes int64 = 4 << 20

	// maxHTMLReviewParseTotalBytes caps total HTML bytes scanned across all
	// files in one version when validating a target index.
	maxHTMLReviewParseTotalBytes int64 = 32 << 20

	// maxHTMLIndexCacheEntries bounds the in-memory immutable version cache.
	maxHTMLIndexCacheEntries = 512
)

var htmlReviewTagRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)

// ValidHTMLReviewTag reports whether tag matches [A-Za-z][A-Za-z0-9_-]{0,63}.
func ValidHTMLReviewTag(tag string) bool {
	return htmlReviewTagRe.MatchString(tag)
}

// HTMLReviewTarget is one validated durable target from scion-review.json.
type HTMLReviewTarget struct {
	Tag     string `json:"tag"`
	File    string `json:"file"`
	Label   string `json:"label"`
	Dynamic bool   `json:"dynamic,omitempty"`
}

// ValidatedHTMLIndex holds the validated target metadata for one immutable
// ready HTML version.
type ValidatedHTMLIndex struct {
	Targets       []HTMLReviewTarget
	ByTag         map[string]HTMLReviewTarget
	DuplicateTags map[string]bool
}

type rawHTMLReviewIndex struct {
	SchemaVersion int                `json:"schemaVersion"`
	Targets       []HTMLReviewTarget `json:"targets"`
}

type htmlIndexLRUEntry struct {
	key string
	val *ValidatedHTMLIndex
}

type htmlIndexCache struct {
	mu      sync.Mutex
	maxSize int
	order   *list.List
	entries map[string]*list.Element
	sf      singleflight.Group
}

func newHTMLIndexCache() *htmlIndexCache {
	return newHTMLIndexCacheWithCap(maxHTMLIndexCacheEntries)
}

func newHTMLIndexCacheWithCap(maxSize int) *htmlIndexCache {
	if maxSize <= 0 {
		maxSize = maxHTMLIndexCacheEntries
	}
	return &htmlIndexCache{
		maxSize: maxSize,
		order:   list.New(),
		entries: make(map[string]*list.Element, maxSize),
	}
}

func (c *htmlIndexCache) get(versionID string) (*ValidatedHTMLIndex, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[versionID]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(elem)
	return elem.Value.(*htmlIndexLRUEntry).val, true
}

func (c *htmlIndexCache) put(versionID string, idx *ValidatedHTMLIndex) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[versionID]; ok {
		elem.Value.(*htmlIndexLRUEntry).val = idx
		c.order.MoveToFront(elem)
		return
	}
	if len(c.entries) >= c.maxSize {
		if back := c.order.Back(); back != nil {
			evicted := back.Value.(*htmlIndexLRUEntry)
			delete(c.entries, evicted.key)
			c.order.Remove(back)
		}
	}
	elem := c.order.PushFront(&htmlIndexLRUEntry{key: versionID, val: idx})
	c.entries[versionID] = elem
}

func emptyHTMLIndex() *ValidatedHTMLIndex {
	return &ValidatedHTMLIndex{
		Targets:       []HTMLReviewTarget{},
		ByTag:         map[string]HTMLReviewTarget{},
		DuplicateTags: map[string]bool{},
	}
}

// loadValidatedHTMLIndex returns the validated scion-review.json target index
// for a ready HTML version, caching by immutable version ID and coalescing
// concurrent cold scans via singleflight. A missing or malformed index returns
// an empty index without error (falling back to version-local commenting).
func (s *Service) loadValidatedHTMLIndex(ctx context.Context, b backend, versionID string, files []File) (*ValidatedHTMLIndex, error) {
	if s.htmlIndexCache != nil {
		if cached, ok := s.htmlIndexCache.get(versionID); ok {
			return cached, nil
		}
		ch := s.htmlIndexCache.sf.DoChan(versionID, func() (any, error) {
			if cached, ok := s.htmlIndexCache.get(versionID); ok {
				return cached, nil
			}
			scanCtx := context.WithoutCancel(ctx)
			idx, err := s.computeValidatedHTMLIndex(scanCtx, b, files)
			if err != nil {
				return nil, err
			}
			s.htmlIndexCache.put(versionID, idx)
			return idx, nil
		})
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case res := <-ch:
			if res.Err != nil {
				return nil, res.Err
			}
			return res.Val.(*ValidatedHTMLIndex), nil
		}
	}
	return s.computeValidatedHTMLIndex(ctx, b, files)
}

func (s *Service) computeValidatedHTMLIndex(ctx context.Context, b backend, files []File) (*ValidatedHTMLIndex, error) {
	var indexFile *File
	htmlFiles := make(map[string]File, len(files))
	for i := range files {
		f := files[i]
		if f.Path == HTMLReviewIndexFile {
			cp := f
			indexFile = &cp
		}
		if f.MediaType == "text/html" {
			htmlFiles[f.Path] = f
		}
	}
	if indexFile == nil || indexFile.Size <= 0 || indexFile.Size > MaxHTMLReviewIndexBytes {
		return emptyHTMLIndex(), nil
	}

	rawBytes, err := readBoundedBlob(ctx, b, indexFile.SHA256, MaxHTMLReviewIndexBytes)
	if err != nil {
		return nil, err
	}
	if len(rawBytes) == 0 || len(rawBytes) > MaxHTMLReviewIndexBytes {
		return emptyHTMLIndex(), nil
	}

	return validateHTMLIndex(ctx, b, rawBytes, htmlFiles)
}

func readBoundedBlob(ctx context.Context, b backend, sha256Hex string, limit int64) ([]byte, error) {
	rc, _, err := b.blobs.Download(ctx, BlobPath(b.hubID, sha256Hex))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	// Read limit+1 bytes so callers can detect oversized content cleanly.
	return io.ReadAll(io.LimitReader(rc, limit+1))
}

func validateHTMLIndex(ctx context.Context, b backend, rawBytes []byte, htmlFiles map[string]File) (*ValidatedHTMLIndex, error) {
	var raw rawHTMLReviewIndex
	dec := json.NewDecoder(bytes.NewReader(rawBytes))
	if err := dec.Decode(&raw); err != nil {
		return emptyHTMLIndex(), nil
	}
	if raw.SchemaVersion != HTMLReviewIndexSchemaVersion {
		return emptyHTMLIndex(), nil
	}
	if len(raw.Targets) == 0 || len(raw.Targets) > MaxHTMLReviewTargets {
		return emptyHTMLIndex(), nil
	}

	// Count tag declarations in the index so any duplicate invalidates that
	// tag across all files.
	declaredCounts := make(map[string]int, len(raw.Targets))
	dupTags := make(map[string]bool)
	for _, t := range raw.Targets {
		declaredCounts[t.Tag]++
		if declaredCounts[t.Tag] > 1 && ValidHTMLReviewTag(t.Tag) {
			dupTags[t.Tag] = true
		}
	}

	// Filter to syntactically valid, unique-in-index targets whose file is an
	// exact uploaded HTML path.
	candidates := make([]HTMLReviewTarget, 0, len(raw.Targets))
	filesToParse := make(map[string]File)
	for _, t := range raw.Targets {
		if declaredCounts[t.Tag] != 1 {
			continue
		}
		if !ValidHTMLReviewTag(t.Tag) {
			continue
		}
		if !validHTMLTargetLabel(t.Label) {
			continue
		}
		t.Label = plaintext.Clean(t.Label, MaxHTMLReviewLabelRunes)
		if t.Label == "" {
			continue
		}
		f, ok := htmlFiles[t.File]
		if !ok {
			continue
		}
		candidates = append(candidates, t)
		filesToParse[t.File] = f
	}
	if len(candidates) == 0 {
		return &ValidatedHTMLIndex{
			Targets:       []HTMLReviewTarget{},
			ByTag:         map[string]HTMLReviewTarget{},
			DuplicateTags: dupTags,
		}, nil
	}

	// Scan all HTML files in the bundle (up to total byte budget) so a tag
	// duplicated across another HTML file is also invalidated.
	for path, f := range htmlFiles {
		filesToParse[path] = f
	}

	// tagTotalCounts counts data-review-id occurrences across all HTML files.
	// tagFileCounts counts occurrences per (file, tag).
	tagTotalCounts := make(map[string]int)
	tagFileCounts := make(map[string]map[string]int)
	var totalRead int64
	for path, f := range filesToParse {
		if f.Size <= 0 {
			continue
		}
		if f.Size > maxHTMLReviewParseFileBytes || totalRead+f.Size > maxHTMLReviewParseTotalBytes {
			// SEC-5: on per-file or per-version byte-budget overflow, discard
			// partial results and fall back to page-level review (cached by versionID).
			return emptyHTMLIndex(), nil
		}
		remaining := maxHTMLReviewParseTotalBytes - totalRead
		counts, n, overflow, err := scanHTMLReviewIDsFromBlob(ctx, b, f.SHA256, maxHTMLReviewParseFileBytes, remaining)
		if err != nil {
			return nil, err
		}
		if overflow {
			return emptyHTMLIndex(), nil
		}
		totalRead += n
		if len(counts) > 0 {
			tagFileCounts[path] = counts
			for tag, c := range counts {
				tagTotalCounts[tag] += c
			}
		}
	}

	valid := make([]HTMLReviewTarget, 0, len(candidates))
	byTag := make(map[string]HTMLReviewTarget, len(candidates))
	for tag, total := range tagTotalCounts {
		if total > 1 && ValidHTMLReviewTag(tag) {
			dupTags[tag] = true
		}
	}
	for _, t := range candidates {
		total := tagTotalCounts[t.Tag]
		inFile := 0
		if fc, ok := tagFileCounts[t.File]; ok {
			inFile = fc[t.Tag]
		}
		if t.Dynamic {
			// Dynamic targets may have 0 static matches, or 1 in their declared
			// file, but never >1 total or a match in a different file.
			if total > 1 || (total == 1 && inFile != 1) {
				continue
			}
		} else {
			// Static targets must have exactly 1 match in their declared file
			// and 0 matches in any other file.
			if total != 1 || inFile != 1 {
				continue
			}
		}
		valid = append(valid, t)
		byTag[t.Tag] = t
	}
	return &ValidatedHTMLIndex{
		Targets:       valid,
		ByTag:         byTag,
		DuplicateTags: dupTags,
	}, nil
}

func validHTMLTargetLabel(label string) bool {
	if !utf8.ValidString(label) || strings.ContainsRune(label, 0) {
		return false
	}
	if strings.TrimSpace(label) == "" {
		return false
	}
	return utf8.RuneCountInString(label) <= MaxHTMLReviewLabelRunes
}

type htmlScanCountingReader struct {
	r io.Reader
	n int64
}

func (c *htmlScanCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func scanHTMLReviewIDsFromBlob(ctx context.Context, b backend, sha256Hex string, maxFileBytes, remainingTotal int64) (map[string]int, int64, bool, error) {
	limit := maxFileBytes
	if remainingTotal < limit {
		limit = remainingTotal
	}
	rc, _, err := b.blobs.Download(ctx, BlobPath(b.hubID, sha256Hex))
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { _ = rc.Close() }()

	cr := &htmlScanCountingReader{r: io.LimitReader(rc, limit+1)}
	counts := scanHTMLReviewIDsReader(cr)
	if cr.n > limit {
		return nil, cr.n, true, nil
	}
	return counts, cr.n, false, nil
}

// scanHTMLReviewIDsReader streams an HTML document through html.NewTokenizer
// and counts every data-review-id attribute value on start and self-closing tags.
func scanHTMLReviewIDsReader(r io.Reader) map[string]int {
	counts := make(map[string]int)
	z := xhtml.NewTokenizer(r)
	for {
		tt := z.Next()
		switch tt {
		case xhtml.ErrorToken:
			return counts
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			_, hasAttr := z.TagName()
			for hasAttr {
				key, val, more := z.TagAttr()
				hasAttr = more
				if string(key) == "data-review-id" {
					tag := string(val)
					if tag != "" {
						counts[tag]++
					}
				}
			}
		}
	}
}
