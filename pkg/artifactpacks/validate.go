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

package artifactpacks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	xhtml "golang.org/x/net/html"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/util/plaintext"
	"github.com/GoogleCloudPlatform/scion/resources"
)

const (
	reviewHelperFilename = "scion-review-helper.js"
	appHelperFilename    = "scion-app-helper.js"
)

// ValidatePackFiles validates a complete map of archive paths to file bytes
// (containing scion-build-pack.json and source/... files) and returns a
// ParsedPack with canonical manifest, SHA-256 digest, ordered file list, and
// script/helper metadata.
func ValidatePackFiles(allFiles map[string][]byte) (*ParsedPack, error) {
	manifestRaw, ok := allFiles[ManifestFilename]
	if !ok {
		return nil, &ValidationError{Issues: []ValidationIssue{{
			Path: ManifestFilename, Code: "missing_manifest",
			Message: "archive root must contain scion-build-pack.json",
		}}}
	}

	manifest, canonicalManifest, err := ParseManifest(manifestRaw)
	if err != nil {
		return nil, err
	}

	var issues []ValidationIssue
	sourceFiles := make(map[string][]byte, len(allFiles))
	sourceRelFiles := make(map[string][]byte, len(allFiles)) // relative to source/

	for p, data := range allFiles {
		if p == ManifestFilename {
			continue
		}
		if !strings.HasPrefix(p, SourcePrefix) {
			issues = append(issues, ValidationIssue{
				Path:    p,
				Code:    "unexpected_root_file",
				Message: "all pack files other than scion-build-pack.json must live under source/",
			})
			continue
		}
		rel := strings.TrimPrefix(p, SourcePrefix)
		sourceFiles[p] = data
		sourceRelFiles[rel] = data
	}

	if len(sourceFiles) == 0 {
		issues = append(issues, ValidationIssue{
			Path:    SourcePrefix,
			Code:    "empty_source",
			Message: "source/ must contain at least one file",
		})
	}

	// Verify entry exists under source/.
	if _, ok := sourceRelFiles[manifest.Entry]; !ok {
		issues = append(issues, ValidationIssue{
			Path:    SourcePrefix + manifest.Entry,
			Code:    "missing_entry",
			Message: fmt.Sprintf("manifest entry %q does not exist under source/", manifest.Entry),
		})
	}

	if len(issues) > 0 {
		return nil, &ValidationError{Issues: issues}
	}

	// Collect HTML files, CSS files, JS files, and detect scripts.
	var htmlPaths []string
	var cssPaths []string
	scriptFileSet := make(map[string]struct{})
	var hasInlineScript bool

	for rel := range sourceRelFiles {
		ext := strings.ToLower(path.Ext(rel))
		switch ext {
		case ".html", ".htm":
			htmlPaths = append(htmlPaths, rel)
		case ".css":
			cssPaths = append(cssPaths, rel)
		case ".js", ".mjs", ".cjs":
			scriptFileSet[SourcePrefix+rel] = struct{}{}
		}
	}
	sort.Strings(htmlPaths)
	sort.Strings(cssPaths)

	// Validate static HTML and CSS references, reject <base> and external URLs.
	for _, rel := range htmlPaths {
		htmlIssues, inlineScript := validateHTMLReferences(rel, sourceRelFiles[rel], sourceRelFiles)
		issues = append(issues, htmlIssues...)
		if inlineScript {
			hasInlineScript = true
			scriptFileSet[SourcePrefix+rel] = struct{}{}
		}
	}
	for _, rel := range cssPaths {
		cssIssues := validateCSSReferences(rel, string(sourceRelFiles[rel]), sourceRelFiles)
		issues = append(issues, cssIssues...)
	}

	// Kind-specific validation.
	officialHelper := false
	switch manifest.Kind {
	case KindHTML:
		if _, hasReview := sourceRelFiles[artifacts.HTMLReviewIndexFile]; hasReview {
			issues = append(issues, ValidationIssue{
				Path:    SourcePrefix + artifacts.HTMLReviewIndexFile,
				Code:    "disallowed_sidecar",
				Message: "html packs must not include scion-review.json; use kind \"review\" instead",
			})
		}
		if _, hasApp := sourceRelFiles[artifacts.AppManifestFilename]; hasApp {
			issues = append(issues, ValidationIssue{
				Path:    SourcePrefix + artifacts.AppManifestFilename,
				Code:    "disallowed_sidecar",
				Message: "html packs must not include scion-app.json; use kind \"app\" instead",
			})
		}

	case KindReview:
		if _, hasApp := sourceRelFiles[artifacts.AppManifestFilename]; hasApp {
			issues = append(issues, ValidationIssue{
				Path:    SourcePrefix + artifacts.AppManifestFilename,
				Code:    "disallowed_sidecar",
				Message: "review packs must not include scion-app.json; use kind \"app\" instead",
			})
		}
		reviewIssues, matchedHelper := validateReviewKind(sourceRelFiles, htmlPaths)
		issues = append(issues, reviewIssues...)
		officialHelper = matchedHelper

	case KindApp:
		appIssues, matchedHelper := validateAppKind(manifest, sourceRelFiles, htmlPaths)
		issues = append(issues, appIssues...)
		officialHelper = matchedHelper
	}

	if len(issues) > 0 {
		return nil, &ValidationError{Issues: issues}
	}

	// Build ordered file list and script metadata.
	orderedPaths := make([]string, 0, len(sourceFiles)+1)
	orderedPaths = append(orderedPaths, ManifestFilename)
	for p := range sourceFiles {
		orderedPaths = append(orderedPaths, p)
	}
	sort.Strings(orderedPaths)

	orderedFiles := make([]FileEntry, 0, len(orderedPaths))
	for _, p := range orderedPaths {
		var sz int64
		if p == ManifestFilename {
			sz = int64(len(canonicalManifest))
		} else {
			sz = int64(len(sourceFiles[p]))
		}
		orderedFiles = append(orderedFiles, FileEntry{Path: p, Size: sz})
	}

	scriptFiles := make([]string, 0, len(scriptFileSet))
	for p := range scriptFileSet {
		scriptFiles = append(scriptFiles, p)
	}
	sort.Strings(scriptFiles)
	hasScripts := len(scriptFiles) > 0 || hasInlineScript

	var warnings []ValidationIssue
	if hasScripts {
		warnings = append(warnings, ValidationIssue{
			Path:    "$",
			Code:    "contains_scripts",
			Message: "pack contains JavaScript; static checks cannot prove dynamic script behavior",
		})
	}
	if (manifest.Kind == KindReview || manifest.Kind == KindApp) && !officialHelper {
		warnings = append(warnings, ValidationIssue{
			Path:    "$",
			Code:    "custom_helper",
			Message: "helper script does not byte-match the bundled official Scion helper release fixture",
		})
	}

	digest := ComputeDigest(canonicalManifest, sourceFiles)
	return &ParsedPack{
		Manifest:          manifest,
		CanonicalManifest: canonicalManifest,
		Digest:            digest,
		Files:             sourceFiles,
		OrderedFiles:      orderedFiles,
		HasScripts:        hasScripts,
		ScriptFiles:       scriptFiles,
		OfficialHelper:    officialHelper,
		Warnings:          warnings,
	}, nil
}

// validateHTMLReferences parses an HTML file with golang.org/x/net/html and
// validates all static asset/link references, inline <style> blocks, style
// attributes, and rejects <base> and external asset dependencies.
func validateHTMLReferences(relPath string, raw []byte, sourceRelFiles map[string][]byte) ([]ValidationIssue, bool) {
	var issues []ValidationIssue
	var hasInlineScript bool
	fullPath := SourcePrefix + relPath

	z := xhtml.NewTokenizer(bytes.NewReader(raw))
	inStyle := false
	inScript := false
	var styleBuf strings.Builder

	for {
		tt := z.Next()
		switch tt {
		case xhtml.ErrorToken:
			if inStyle && styleBuf.Len() > 0 {
				issues = append(issues, validateCSSReferences(relPath, styleBuf.String(), sourceRelFiles)...)
			}
			return issues, hasInlineScript

		case xhtml.TextToken:
			if inStyle {
				styleBuf.Write(z.Text())
			}
			if inScript && strings.TrimSpace(string(z.Text())) != "" {
				hasInlineScript = true
			}

		case xhtml.EndTagToken:
			tn, _ := z.TagName()
			tag := strings.ToLower(string(tn))
			if tag == "style" && inStyle {
				issues = append(issues, validateCSSReferences(relPath, styleBuf.String(), sourceRelFiles)...)
				styleBuf.Reset()
				inStyle = false
			}
			if tag == "script" {
				inScript = false
			}

		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			tn, hasAttr := z.TagName()
			tag := strings.ToLower(string(tn))
			if tag == "base" {
				issues = append(issues, ValidationIssue{
					Path:    fullPath,
					Code:    "disallowed_base_tag",
					Message: "<base> elements are not allowed in build packs",
				})
			}
			if tag == "style" && tt == xhtml.StartTagToken {
				inStyle = true
				styleBuf.Reset()
			}
			if tag == "script" && tt == xhtml.StartTagToken {
				inScript = true
			}

			var hasScriptSrc bool
			for hasAttr {
				k, v, more := z.TagAttr()
				hasAttr = more
				attr := strings.ToLower(string(k))
				val := strings.TrimSpace(string(v))

				if attr == "style" && val != "" {
					issues = append(issues, validateCSSReferences(relPath, val, sourceRelFiles)...)
					continue
				}
				if tag == "script" && attr == "src" {
					hasScriptSrc = true
				}
				if isEventHandlerAttr(attr) {
					hasInlineScript = true
				}

				switch {
				case tag == "a" && attr == "href":
					issues = append(issues, checkStaticURL(relPath, val, true, sourceRelFiles)...)
				case tag == "area" && attr == "href":
					issues = append(issues, checkStaticURL(relPath, val, true, sourceRelFiles)...)
				case (tag == "link" && attr == "href") ||
					(tag == "script" && attr == "src") ||
					(tag == "img" && attr == "src") ||
					(tag == "source" && attr == "src") ||
					(tag == "video" && (attr == "src" || attr == "poster")) ||
					(tag == "audio" && attr == "src") ||
					(tag == "iframe" && attr == "src") ||
					(tag == "embed" && attr == "src") ||
					(tag == "object" && attr == "data") ||
					(tag == "track" && attr == "src"):
					issues = append(issues, checkStaticURL(relPath, val, false, sourceRelFiles)...)
				case (tag == "img" || tag == "source") && attr == "srcset":
					for _, candidate := range parseSrcsetURLs(val) {
						issues = append(issues, checkStaticURL(relPath, candidate, false, sourceRelFiles)...)
					}
				}
			}
			if tag == "script" && !hasScriptSrc && tt == xhtml.SelfClosingTagToken {
				hasInlineScript = true
			}
		}
	}
}

func isEventHandlerAttr(attr string) bool {
	return len(attr) > 2 && strings.HasPrefix(attr, "on")
}

func parseSrcsetURLs(srcset string) []string {
	var urls []string
	for _, part := range strings.Split(srcset, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		fields := strings.Fields(part)
		if len(fields) > 0 {
			urls = append(urls, fields[0])
		}
	}
	return urls
}

var (
	cssCommentRe = regexp.MustCompile(`(?s)/\*.*?\*/`)
	cssImportRe  = regexp.MustCompile(`(?i)@import\s+(?:url\(\s*(?:"([^"]*)"|'([^']*)'|([^)\s"']+))\s*\)|"([^"]*)"|'([^']*)')`)
	cssURLRe     = regexp.MustCompile(`(?i)url\(\s*(?:"([^"]*)"|'([^']*)'|([^)\s"']+))\s*\)`)
)

// validateCSSReferences extracts @import and url(...) references from CSS
// (after stripping comments) and validates each against source/.
func validateCSSReferences(relPath, cssText string, sourceRelFiles map[string][]byte) []ValidationIssue {
	var issues []ValidationIssue
	stripped := cssCommentRe.ReplaceAllString(cssText, "")

	for _, m := range cssImportRe.FindAllStringSubmatch(stripped, -1) {
		for i := 1; i < len(m); i++ {
			if m[i] != "" {
				issues = append(issues, checkStaticURL(relPath, strings.TrimSpace(m[i]), false, sourceRelFiles)...)
				break
			}
		}
	}
	for _, m := range cssURLRe.FindAllStringSubmatch(stripped, -1) {
		for i := 1; i < len(m); i++ {
			if m[i] != "" {
				issues = append(issues, checkStaticURL(relPath, strings.TrimSpace(m[i]), false, sourceRelFiles)...)
				break
			}
		}
	}
	return issues
}

// checkStaticURL validates a single static URL reference from relPath.
// allowNavSchemes permits fragment-only and mailto: links on <a href>.
func checkStaticURL(containingRelPath, rawURL string, allowNavSchemes bool, sourceRelFiles map[string][]byte) []ValidationIssue {
	fullPath := SourcePrefix + containingRelPath
	u := strings.TrimSpace(rawURL)
	if u == "" || strings.HasPrefix(u, "#") {
		return nil
	}

	lower := strings.ToLower(u)
	if strings.HasPrefix(lower, "data:") {
		return nil
	}
	if allowNavSchemes && strings.HasPrefix(lower, "mailto:") {
		return nil
	}
	if strings.HasPrefix(lower, "javascript:") {
		return []ValidationIssue{{
			Path:    fullPath,
			Code:    "disallowed_url",
			Message: fmt.Sprintf("disallowed javascript: URL %q", u),
		}}
	}
	if strings.HasPrefix(u, "//") || hasURLScheme(lower) {
		return []ValidationIssue{{
			Path:    fullPath,
			Code:    "external_asset_ref",
			Message: fmt.Sprintf("external URL reference %q is not allowed in offline build packs", u),
		}}
	}
	if strings.HasPrefix(u, "/") {
		return []ValidationIssue{{
			Path:    fullPath,
			Code:    "absolute_asset_ref",
			Message: fmt.Sprintf("root-relative URL %q must be relative to containing file", u),
		}}
	}

	// Strip query and fragment for local file resolution.
	refPath := u
	if idx := strings.IndexAny(refPath, "?#"); idx >= 0 {
		refPath = refPath[:idx]
	}
	if refPath == "" {
		return nil
	}

	baseDir := path.Dir(containingRelPath)
	resolved := path.Clean(path.Join(baseDir, refPath))
	if resolved == "." || resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/") {
		return []ValidationIssue{{
			Path:    fullPath,
			Code:    "escaped_asset_ref",
			Message: fmt.Sprintf("reference %q escapes source/", u),
		}}
	}
	if _, ok := sourceRelFiles[resolved]; !ok {
		return []ValidationIssue{{
			Path:    fullPath,
			Code:    "unresolved_asset_ref",
			Message: fmt.Sprintf("reference %q resolves to %q which does not exist under source/", u, resolved),
		}}
	}
	return nil
}

func hasURLScheme(lower string) bool {
	colon := strings.IndexByte(lower, ':')
	if colon <= 0 {
		return false
	}
	for i := 0; i < colon; i++ {
		c := lower[i]
		if i == 0 && (c < 'a' || c > 'z') {
			return false
		}
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

// validateReviewKind enforces kind=review requirements:
//   - source/scion-review.json required and valid (matching pkg/artifacts/html_index.go)
//   - local review helper script required (scion-review-helper.js)
//   - checks whether the helper byte-matches the bundled official fixture
func validateReviewKind(sourceRelFiles map[string][]byte, htmlPaths []string) ([]ValidationIssue, bool) {
	var issues []ValidationIssue

	indexRaw, ok := sourceRelFiles[artifacts.HTMLReviewIndexFile]
	if !ok {
		issues = append(issues, ValidationIssue{
			Path:    SourcePrefix + artifacts.HTMLReviewIndexFile,
			Code:    "missing_review_index",
			Message: "review packs require source/scion-review.json",
		})
	} else {
		issues = append(issues, validateReviewIndexBytes(indexRaw, sourceRelFiles, htmlPaths)...)
	}

	helperPath, helperBytes := findHelperFile(sourceRelFiles, reviewHelperFilename)
	if helperPath == "" {
		issues = append(issues, ValidationIssue{
			Path:    SourcePrefix + reviewHelperFilename,
			Code:    "missing_review_helper",
			Message: "review packs require the local scion-review-helper.js script",
		})
		return issues, false
	}
	official := matchesBundledFixture("scion-artifacts/html-review/scion-review-helper.js", helperBytes)
	return issues, official
}

// validateAppKind enforces kind=app requirements:
//   - source/scion-app.json required and valid via artifacts.ParseAndValidateAppManifest
//   - local combined app helper script required (scion-app-helper.js)
//   - optional scion-review.json validated if present; no second scion-review-helper.js
func validateAppKind(manifest Manifest, sourceRelFiles map[string][]byte, htmlPaths []string) ([]ValidationIssue, bool) {
	var issues []ValidationIssue

	appRaw, ok := sourceRelFiles[artifacts.AppManifestFilename]
	if !ok {
		issues = append(issues, ValidationIssue{
			Path:    SourcePrefix + artifacts.AppManifestFilename,
			Code:    "missing_app_manifest",
			Message: "app packs require source/scion-app.json",
		})
	} else if _, _, _, err := artifacts.ParseAndValidateAppManifest(appRaw, manifest.Entry); err != nil {
		issues = append(issues, ValidationIssue{
			Path:    SourcePrefix + artifacts.AppManifestFilename,
			Code:    "invalid_app_manifest",
			Message: err.Error(),
		})
	}

	if reviewHelperPath, _ := findHelperFile(sourceRelFiles, reviewHelperFilename); reviewHelperPath != "" {
		issues = append(issues, ValidationIssue{
			Path:    SourcePrefix + reviewHelperPath,
			Code:    "duplicate_review_helper",
			Message: "app packs must use the combined scion-app-helper.js without a second scion-review-helper.js",
		})
	}

	if reviewRaw, hasReview := sourceRelFiles[artifacts.HTMLReviewIndexFile]; hasReview {
		issues = append(issues, validateReviewIndexBytes(reviewRaw, sourceRelFiles, htmlPaths)...)
	}

	helperPath, helperBytes := findHelperFile(sourceRelFiles, appHelperFilename)
	if helperPath == "" {
		issues = append(issues, ValidationIssue{
			Path:    SourcePrefix + appHelperFilename,
			Code:    "missing_app_helper",
			Message: "app packs require the local combined scion-app-helper.js script",
		})
		return issues, false
	}
	official := matchesBundledFixture("scion-artifacts/interactive-app/scion-app-helper.js", helperBytes)
	return issues, official
}

type rawReviewIndex struct {
	SchemaVersion int                          `json:"schemaVersion"`
	Targets       []artifacts.HTMLReviewTarget `json:"targets"`
}

func validateReviewIndexBytes(raw []byte, sourceRelFiles map[string][]byte, htmlPaths []string) []ValidationIssue {
	indexPath := SourcePrefix + artifacts.HTMLReviewIndexFile
	if len(raw) == 0 || len(raw) > artifacts.MaxHTMLReviewIndexBytes {
		return []ValidationIssue{{
			Path:    indexPath,
			Code:    "invalid_review_index",
			Message: fmt.Sprintf("scion-review.json must be between 1 and %d bytes", artifacts.MaxHTMLReviewIndexBytes),
		}}
	}
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return []ValidationIssue{{
			Path:    indexPath,
			Code:    "invalid_review_index",
			Message: "scion-review.json must be valid UTF-8 without NUL bytes",
		}}
	}

	var idx rawReviewIndex
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&idx); err != nil {
		return []ValidationIssue{{
			Path:    indexPath,
			Code:    "invalid_review_index",
			Message: fmt.Sprintf("invalid scion-review.json: %v", err),
		}}
	}
	if idx.SchemaVersion != artifacts.HTMLReviewIndexSchemaVersion {
		return []ValidationIssue{{
			Path:    indexPath,
			Code:    "invalid_review_index",
			Message: fmt.Sprintf("scion-review.json schemaVersion must be %d", artifacts.HTMLReviewIndexSchemaVersion),
		}}
	}
	if len(idx.Targets) == 0 || len(idx.Targets) > artifacts.MaxHTMLReviewTargets {
		return []ValidationIssue{{
			Path:    indexPath,
			Code:    "invalid_review_index",
			Message: fmt.Sprintf("scion-review.json must declare between 1 and %d targets", artifacts.MaxHTMLReviewTargets),
		}}
	}

	// Scan all HTML files for data-review-id occurrences.
	tagTotalCounts := make(map[string]int)
	tagFileCounts := make(map[string]map[string]int)
	for _, hp := range htmlPaths {
		counts := scanHTMLReviewIDs(sourceRelFiles[hp])
		if len(counts) > 0 {
			tagFileCounts[hp] = counts
			for tag, c := range counts {
				tagTotalCounts[tag] += c
			}
		}
	}

	var issues []ValidationIssue
	seenTags := make(map[string]int, len(idx.Targets))
	for _, t := range idx.Targets {
		seenTags[t.Tag]++
	}
	for tag, count := range seenTags {
		if count > 1 {
			issues = append(issues, ValidationIssue{
				Path:    indexPath,
				Code:    "duplicate_review_tag",
				Message: fmt.Sprintf("duplicate target tag %q in scion-review.json", tag),
			})
		}
	}

	for _, t := range idx.Targets {
		if !artifacts.ValidHTMLReviewTag(t.Tag) {
			issues = append(issues, ValidationIssue{
				Path:    indexPath,
				Code:    "invalid_review_tag",
				Message: fmt.Sprintf("invalid review target tag %q", t.Tag),
			})
			continue
		}
		if !utf8.ValidString(t.Label) || strings.ContainsRune(t.Label, 0) ||
			strings.TrimSpace(t.Label) == "" ||
			utf8.RuneCountInString(t.Label) > artifacts.MaxHTMLReviewLabelRunes ||
			plaintext.Clean(t.Label, artifacts.MaxHTMLReviewLabelRunes) == "" {
			issues = append(issues, ValidationIssue{
				Path:    indexPath,
				Code:    "invalid_review_label",
				Message: fmt.Sprintf("invalid label for target %q", t.Tag),
			})
		}
		if _, exists := sourceRelFiles[t.File]; !exists || !IsHTMLPath(t.File) {
			issues = append(issues, ValidationIssue{
				Path:    indexPath,
				Code:    "missing_review_target_file",
				Message: fmt.Sprintf("target %q references missing or non-HTML file %q", t.Tag, t.File),
			})
			continue
		}
		total := tagTotalCounts[t.Tag]
		inFile := 0
		if fc, ok := tagFileCounts[t.File]; ok {
			inFile = fc[t.Tag]
		}
		if t.Dynamic {
			if total > 1 || (total == 1 && inFile != 1) {
				issues = append(issues, ValidationIssue{
					Path:    SourcePrefix + t.File,
					Code:    "duplicate_review_id",
					Message: fmt.Sprintf("dynamic target %q has conflicting static data-review-id declarations", t.Tag),
				})
			}
		} else {
			if total != 1 || inFile != 1 {
				issues = append(issues, ValidationIssue{
					Path:    SourcePrefix + t.File,
					Code:    "invalid_review_target_anchor",
					Message: fmt.Sprintf("static target %q must appear exactly once as data-review-id in %q (found %d in file, %d total)", t.Tag, t.File, inFile, total),
				})
			}
		}
	}

	return issues
}

func scanHTMLReviewIDs(raw []byte) map[string]int {
	counts := make(map[string]int)
	z := xhtml.NewTokenizer(bytes.NewReader(raw))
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

func findHelperFile(sourceRelFiles map[string][]byte, filename string) (string, []byte) {
	if data, ok := sourceRelFiles[filename]; ok {
		return filename, data
	}
	var matches []string
	for rel := range sourceRelFiles {
		if path.Base(rel) == filename {
			matches = append(matches, rel)
		}
	}
	sort.Strings(matches)
	if len(matches) > 0 {
		return matches[0], sourceRelFiles[matches[0]]
	}
	return "", nil
}

func matchesBundledFixture(skillRelPath string, candidate []byte) bool {
	fixture, err := fs.ReadFile(resources.PlatformSkillsFS(), skillRelPath)
	if err != nil {
		return false
	}
	return bytes.Equal(fixture, candidate)
}
