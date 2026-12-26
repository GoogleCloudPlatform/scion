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

package projectbundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/util/rootopen"
	"github.com/Masterminds/semver/v3"
	"gopkg.in/yaml.v3"
)

const (
	// DefaultMaxDataPlaneTotalBytes is the default total byte cap for application
	// data-plane files (bin/, scripts/, files/): 256 MiB.
	DefaultMaxDataPlaneTotalBytes int64 = 256 * mib

	// DefaultMaxDataPlaneFiles is the default file count cap for application
	// data-plane files.
	DefaultMaxDataPlaneFiles = 20000

	// DefaultMaxDataPlaneFileBytes is the default per-file byte cap for
	// application data-plane files: 64 MiB.
	DefaultMaxDataPlaneFileBytes int64 = 64 * mib
)

// SourceLimits bounds source-mode reads (git-fetched or local application trees).
type SourceLimits struct {
	Limits
	MaxTotalBytes int64
	MaxFiles      int
	MaxFileBytes  int64
}

// DefaultSourceLimits returns the default source-mode limits matching hosted fetch caps.
func DefaultSourceLimits() SourceLimits {
	return SourceLimits{
		Limits:        HostedLimits(),
		MaxTotalBytes: DefaultMaxDataPlaneTotalBytes,
		MaxFiles:      DefaultMaxDataPlaneFiles,
		MaxFileBytes:  DefaultMaxDataPlaneFileBytes,
	}
}

func (l SourceLimits) withDefaults() SourceLimits {
	l.Limits = l.Limits.withDefaults()
	if l.MaxTotalBytes <= 0 {
		l.MaxTotalBytes = DefaultMaxDataPlaneTotalBytes
	}
	if l.MaxFiles <= 0 {
		l.MaxFiles = DefaultMaxDataPlaneFiles
	}
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = DefaultMaxDataPlaneFileBytes
	}
	return l
}

// Index is the computed file index produced by ReadSource.
type Index struct {
	// ControlPlane holds files belonging to declared templates, harness configs,
	// skills, and pre-start hooks.
	ControlPlane []FileEntry
	// DataPlane holds files under bin/, scripts/, and files/.
	DataPlane []FileEntry
	// All holds the sorted union of ControlPlane and DataPlane.
	All []FileEntry
}

// OpenFile opens one verified bundle file for streaming read through the
// confined *os.Root.
func (b *Bundle) OpenFile(relPath string) (*os.File, os.FileInfo, error) {
	if b == nil || b.root == nil {
		return nil, nil, newError(ErrCodeInvalidBundle, relPath, "bundle is closed", nil)
	}
	if err := validateRelativePath(relPath, 0); err != nil {
		return nil, nil, err
	}
	return rootopen.OpenRegularForRead(b.root, relPath, nil)
}

// SourceReadOptions controls optional behaviors when reading a source-mode tree.
type SourceReadOptions struct {
	// MaterializedURITemplates indicates that external templates[].uri entries
	// have already been materialized on disk under templates/<slug>/ (for
	// example in a Hub staging directory or extracted appsnapshot).
	//
	// When false (raw source mode, the default):
	//   - uri: templates do not require files under templates/<slug>/
	//   - existing local files or directories under templates/<slug>/ fail
	//     validation with ErrCodeInvalidBundle.
	//
	// When true (materialized mode):
	//   - uri: templates require at least one file under templates/<slug>/
	//   - those files are indexed into Index.ControlPlane.
	MaterializedURITemplates bool
}

// ReadSourceDir opens dir as an *os.Root and reads it in source mode.
// The returned *Bundle owns the *os.Root (but does not delete dir on Close).
func ReadSourceDir(dir string, lim SourceLimits) (*Bundle, Index, error) {
	return ReadSourceDirWithOptions(dir, lim, SourceReadOptions{})
}

// ReadSourceDirWithOptions opens dir as an *os.Root and reads it in source mode
// with the given options. The returned *Bundle owns the *os.Root (but does not
// delete dir on Close).
func ReadSourceDirWithOptions(dir string, lim SourceLimits, opts SourceReadOptions) (*Bundle, Index, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, Index{}, newError(ErrCodeInvalidBundle, "", "cannot open source directory", err)
	}
	b, idx, err := readSourceFromRoot(root, dir, true, lim, opts)
	if err != nil {
		_ = root.Close()
		return nil, Index{}, err
	}
	return b, idx, nil
}

// ReadSource reads a git-fetched or local tree in source mode from root.
// The caller retains ownership of root; calling Close on the returned *Bundle
// does not close root.
func ReadSource(root *os.Root, lim SourceLimits) (*Bundle, Index, error) {
	return ReadSourceWithOptions(root, lim, SourceReadOptions{})
}

// ReadSourceWithOptions reads a git-fetched or local tree in source mode from
// root with the given options. The caller retains ownership of root; calling
// Close on the returned *Bundle does not close root.
func ReadSourceWithOptions(root *os.Root, lim SourceLimits, opts SourceReadOptions) (*Bundle, Index, error) {
	if root == nil {
		return nil, Index{}, newError(ErrCodeInvalidBundle, "", "source root is nil", nil)
	}
	return readSourceFromRoot(root, "", false, lim, opts)
}

func readSourceFromRoot(root *os.Root, dir string, ownsRoot bool, lim SourceLimits, opts SourceReadOptions) (*Bundle, Index, error) {
	sl := lim.withDefaults()
	l := sl.Limits

	manifestBytes, err := readBoundedFromRoot(root, ManifestFilename, l.MaxManifestBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, Index{}, newError(ErrCodeInvalidBundle, ManifestFilename, "source tree is missing scion-project.yaml", err)
		}
		return nil, Index{}, err
	}

	manifest, err := decodeSourceManifest(manifestBytes, l, root)
	if err != nil {
		return nil, Index{}, err
	}

	var readme string
	if readmeBytes, err := readBoundedFromRoot(root, ReadmeFilename, l.MaxReadmeBytes); err == nil {
		readme = string(readmeBytes)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, Index{}, err
	}

	uriTemplateSlugs := make(map[string]bool)
	for _, tmpl := range manifest.Templates {
		if tmpl.URI != "" {
			uriTemplateSlugs[tmpl.Slug] = true
		}
	}

	var (
		cpCount   int
		cpBytes   = int64(len(manifestBytes)) + int64(len(readme))
		dpCount   int
		dpBytes   int64
		cpEntries []FileEntry
		dpEntries []FileEntry
	)

	walkErr := fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return newError(ErrCodeInvalidBundle, rel, "failed to walk source tree", err)
		}
		if rel == "." {
			return nil
		}
		// Skip .git directory cleanly in source mode.
		if d.IsDir() && strings.EqualFold(d.Name(), ".git") {
			return fs.SkipDir
		}
		if hasDotGitSegment(rel) {
			return nil
		}

		info, err := root.Lstat(rel)
		if err != nil {
			return newError(ErrCodeInvalidBundle, rel, "failed to stat source entry", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return newError(ErrCodeInvalidBundle, rel, "source tree must not contain symlinks", nil)
		}
		if info.IsDir() {
			if !opts.MaterializedURITemplates && len(uriTemplateSlugs) > 0 {
				if slug, ok := strings.CutPrefix(rel, "templates/"); ok && !strings.Contains(slug, "/") && uriTemplateSlugs[slug] {
					return newError(ErrCodeInvalidBundle, rel,
						fmt.Sprintf("template %q declares uri but local directory templates/%s/ also exists", slug, slug), nil)
				}
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return newError(ErrCodeInvalidBundle, rel, "source tree must contain only regular files", nil)
		}
		if isHardlink(info) {
			return newError(ErrCodeInvalidBundle, rel, "source tree must not contain hardlinks", nil)
		}

		if err := validateRelativePath(rel, l.MaxPathBytes); err != nil {
			return err
		}
		if rel == ManifestFilename || rel == ReadmeFilename {
			return nil
		}

		if !opts.MaterializedURITemplates && len(uriTemplateSlugs) > 0 {
			if rest, ok := strings.CutPrefix(rel, "templates/"); ok {
				if slug, _, hasSlash := strings.Cut(rest, "/"); hasSlash && uriTemplateSlugs[slug] {
					return newError(ErrCodeInvalidBundle, "templates/"+slug,
						fmt.Sprintf("template %q declares uri but local directory templates/%s/ also exists", slug, slug), nil)
				}
			}
		}

		isDP := IsDataPlanePath(rel)
		isCP := !isDP && isControlPlaneOwnedByManifest(manifest, rel, opts.MaterializedURITemplates)
		if !isDP && !isCP {
			// Ignore non-app repo metadata files outside declared control-plane and data-plane trees.
			return nil
		}

		size := info.Size()
		if isDP {
			dpCount++
			if dpCount > sl.MaxFiles {
				return newError(ErrCodeBundleTooLarge, rel,
					fmt.Sprintf("application data-plane exceeds maximum file count (%d)", sl.MaxFiles), nil)
			}
			if size > sl.MaxFileBytes {
				return newError(ErrCodeBundleTooLarge, rel,
					fmt.Sprintf("application data-plane file exceeds limit of %d bytes", sl.MaxFileBytes), nil)
			}
			dpBytes += size
			if dpBytes > sl.MaxTotalBytes {
				return newError(ErrCodeBundleTooLarge, rel,
					fmt.Sprintf("application data-plane exceeds total limit of %d bytes", sl.MaxTotalBytes), nil)
			}
		} else {
			cpCount++
			if cpCount > l.MaxFiles {
				return newError(ErrCodeBundleTooLarge, rel,
					fmt.Sprintf("control-plane exceeds maximum file count (%d)", l.MaxFiles), nil)
			}
			if err := checkPerKindFileLimit(rel, size, l); err != nil {
				return err
			}
			cpBytes += size
			if cpBytes > l.MaxUnpackedBytes {
				return newError(ErrCodeBundleTooLarge, rel,
					fmt.Sprintf("control-plane exceeds limit of %d bytes", l.MaxUnpackedBytes), nil)
			}
		}

		f, _, err := rootopen.OpenRegularForRead(root, rel, info)
		if err != nil {
			return newError(ErrCodeInvalidBundle, rel, "failed to open source file", err)
		}
		h := sha256.New()
		n, copyErr := io.Copy(h, io.LimitReader(f, size+1))
		_ = f.Close()
		if copyErr != nil {
			return newError(ErrCodeInvalidBundle, rel, "failed to read source file", copyErr)
		}
		if n != size {
			return newError(ErrCodeIntegrityMismatch, rel, "file size changed during source read", nil)
		}

		fe := FileEntry{
			Path:   rel,
			SHA256: hex.EncodeToString(h.Sum(nil)),
			Size:   size,
			Mode:   formatMode(info.Mode()),
		}
		if isDP {
			dpEntries = append(dpEntries, fe)
		} else {
			cpEntries = append(cpEntries, fe)
		}
		return nil
	})
	if walkErr != nil {
		return nil, Index{}, walkErr
	}

	sort.Slice(cpEntries, func(i, j int) bool { return cpEntries[i].Path < cpEntries[j].Path })
	sort.Slice(dpEntries, func(i, j int) bool { return dpEntries[i].Path < dpEntries[j].Path })

	all := make([]FileEntry, 0, len(cpEntries)+len(dpEntries))
	all = append(all, cpEntries...)
	all = append(all, dpEntries...)
	sort.Slice(all, func(i, j int) bool { return all[i].Path < all[j].Path })

	manifest.Files = all

	if err := validateResourceFilesPresentWithOptions(manifest, opts.MaterializedURITemplates); err != nil {
		return nil, Index{}, err
	}

	digest, err := ComputeDigest(manifest)
	if err != nil {
		return nil, Index{}, err
	}

	idx := Index{
		ControlPlane: cpEntries,
		DataPlane:    dpEntries,
		All:          all,
	}
	b := &Bundle{
		Manifest: manifest,
		Digest:   digest,
		Readme:   readme,
		root:     root,
		tempDir:  dir,
		ownsDir:  false,
		ownsRoot: ownsRoot,
	}
	return b, idx, nil
}

// decodeSourceManifest decodes a source-mode scion-project.yaml, enforcing
// source-mode rules (forbidding files index and workspace.gitRemote/defaultBranch,
// and resolving skill versions from SKILL.md front matter or metadata.version).
func decodeSourceManifest(data []byte, l Limits, root *os.Root) (*Manifest, error) {
	if int64(len(data)) > l.MaxManifestBytes {
		return nil, newError(ErrCodeBundleTooLarge, ManifestFilename,
			fmt.Sprintf("manifest exceeds limit of %d bytes", l.MaxManifestBytes), nil)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, newError(ErrCodeInvalidBundle, ManifestFilename, "manifest is empty", nil)
	}

	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err != nil {
		return nil, newError(ErrCodeInvalidBundle, ManifestFilename, "invalid YAML syntax", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, newError(ErrCodeInvalidBundle, ManifestFilename, "manifest must be a single YAML document", err)
	}

	nodeCount := 0
	if err := validateYAMLNode(&doc, 0, &nodeCount, l); err != nil {
		return nil, err
	}

	apiVer, minVer := extractManifestHeader(&doc)
	if apiVer == "" {
		return nil, newError(ErrCodeInvalidBundle, ManifestFilename, "manifest is missing required field apiVersion", nil)
	}
	if !IsSupportedVersion(apiVer) {
		msg := fmt.Sprintf("unsupported bundle apiVersion %q (supported: %s)", apiVer, strings.Join(SupportedVersions, ", "))
		if minVer != "" {
			msg += fmt.Sprintf("; requires Scion >= %s", minVer)
		}
		err := newError(ErrCodeUnsupportedVersion, ManifestFilename, msg, nil)
		err.Details = map[string]any{
			"apiVersion":        apiVer,
			"supportedVersions": SupportedVersions,
		}
		if minVer != "" {
			err.Details["minScionVersion"] = minVer
		}
		return nil, err
	}

	var m Manifest
	strictDec := yaml.NewDecoder(bytes.NewReader(data))
	strictDec.KnownFields(true)
	if err := strictDec.Decode(&m); err != nil {
		return nil, newError(ErrCodeInvalidBundle, ManifestFilename, "manifest decode failed: "+sanitizeYAMLError(err), err)
	}

	// Source-mode restrictions (design §4.2, AC-6).
	if len(m.Files) > 0 {
		return nil, newError(ErrCodeInvalidBundle, ManifestFilename,
			"manifest files index is forbidden in source mode", nil)
	}
	if m.Application != nil && m.Application.Source != nil {
		return nil, newError(ErrCodeInvalidBundle, ManifestFilename,
			"application.source is forbidden in source mode", nil)
	}
	if m.Project != nil && m.Project.Workspace != nil {
		if m.Project.Workspace.GitRemote != "" {
			return nil, newError(ErrCodeInvalidBundle, ManifestFilename,
				"project.workspace.gitRemote is forbidden in source mode", nil)
		}
		if m.Project.Workspace.DefaultBranch != "" {
			return nil, newError(ErrCodeInvalidBundle, ManifestFilename,
				"project.workspace.defaultBranch is forbidden in source mode", nil)
		}
	}

	// In source mode, skills live at skills/<slug>/ with no <version>/ level;
	// resolve their version from SKILL.md front matter falling back to metadata.version.
	for i := range m.Skills {
		sk := &m.Skills[i]
		if len(sk.Versions) == 0 {
			if !isValidSlug(sk.Slug) {
				return nil, newError(ErrCodeInvalidBundle, ManifestFilename,
					fmt.Sprintf("skill slug %q is invalid", sk.Slug), nil)
			}
			ver, err := resolveSourceSkillVersion(root, sk.Slug, m.Metadata.Version, l.MaxSkillFileBytes)
			if err != nil {
				return nil, err
			}
			sk.Versions = []SkillVersionEntry{{
				Version: ver,
				Path:    "skills/" + sk.Slug,
			}}
		}
	}

	if err := validateSourceManifest(&m, l); err != nil {
		return nil, err
	}
	return &m, nil
}

// validateSourceManifest runs validateManifest while permitting source-mode
// skill paths (skills/<slug>) in addition to archive-mode paths (skills/<slug>/<version>).
func validateSourceManifest(m *Manifest, l Limits) error {
	// Temporarily rewrite source-mode skill paths to archive-mode form for
	// validateManifest, then restore them so disk lookups find skills/<slug>.
	type savedPath struct {
		skillIdx int
		verIdx   int
		orig     string
	}
	var saved []savedPath
	for i := range m.Skills {
		sk := &m.Skills[i]
		sourcePath := "skills/" + sk.Slug
		for j := range sk.Versions {
			if sk.Versions[j].Path == sourcePath {
				saved = append(saved, savedPath{i, j, sourcePath})
				sk.Versions[j].Path = sourcePath + "/" + sk.Versions[j].Version
			}
		}
	}
	err := validateManifestWithOptions(m, l, manifestValidationOptions{allowTemplateURIs: true})
	for _, s := range saved {
		m.Skills[s.skillIdx].Versions[s.verIdx].Path = s.orig
	}
	return err
}

func resolveSourceSkillVersion(root *os.Root, slug, fallbackVersion string, maxBytes int64) (string, error) {
	skillMDPath := "skills/" + slug + "/SKILL.md"
	data, err := readBoundedFromRoot(root, skillMDPath, maxBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", newError(ErrCodeInvalidBundle, skillMDPath,
				fmt.Sprintf("skill %q is missing required SKILL.md", slug), err)
		}
		return "", err
	}
	ver := extractFrontMatterVersion(data)
	if ver == "" {
		ver = strings.TrimSpace(fallbackVersion)
	}
	if ver == "" {
		return "", newError(ErrCodeInvalidBundle, skillMDPath,
			fmt.Sprintf("skill %q has no version in SKILL.md front matter or metadata.version", slug), nil)
	}
	if _, err := semver.NewVersion(ver); err != nil {
		return "", newError(ErrCodeInvalidBundle, skillMDPath,
			fmt.Sprintf("skill %q version %q is not valid semver", slug, ver), err)
	}
	return ver, nil
}

func extractFrontMatterVersion(data []byte) string {
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(s, "---\n") {
		return ""
	}
	rest := s[4:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return ""
	}
	fm := rest[:end]
	var fields struct {
		Version string `yaml:"version"`
	}
	if err := yaml.Unmarshal([]byte(fm), &fields); err != nil {
		return ""
	}
	return strings.TrimSpace(fields.Version)
}

func isControlPlaneOwnedByManifest(m *Manifest, relPath string, includeURITemplates bool) bool {
	for _, tmpl := range m.Templates {
		if tmpl.Path == "" && !includeURITemplates {
			continue
		}
		if strings.HasPrefix(relPath, tmpl.EffectivePath()+"/") {
			return true
		}
	}
	for _, hc := range m.HarnessConfigs {
		if strings.HasPrefix(relPath, hc.Path+"/") {
			return true
		}
	}
	for _, sk := range m.Skills {
		for _, v := range sk.Versions {
			if strings.HasPrefix(relPath, v.Path+"/") {
				return true
			}
		}
	}
	if m.PreStartHook != nil && relPath == m.PreStartHook.Path {
		return true
	}
	return false
}
