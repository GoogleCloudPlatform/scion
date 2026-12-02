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

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/GoogleCloudPlatform/scion/pkg/agenthome"
	"github.com/GoogleCloudPlatform/scion/pkg/agentplugin"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

// Skills reach an agent home only through pkg/agenthome: each skill
// directory is installed with InstallTreeFrom (or InstallTreeFS for the
// embedded platform skills), which reads its source through descriptors
// without following a link and replaces the skill in the home without
// following one either. A skill is a unit: installing it replaces any
// earlier copy of the same name as a whole.

// skillTreeLimits bounds one skill directory installed into an agent home.
var skillTreeLimits = agenthome.Limits{MaxFiles: 4096, MaxBytes: 64 << 20, MaxDepth: 32}

// errSkillsDirInvalid is the error for a skills_dir that is not a path
// inside the agent home. It names the field, never the value.
var errSkillsDirInvalid = errors.New("harness skills_dir must be a relative path inside the agent home")

// errSkillPathRefused is the error for a skill install refused because a
// directory on the skill's path, in the agent home (the skills directory
// or one of its parents) or in the skill's source, is a symbolic link or
// not a directory. It is a fixed text that names no path.
var errSkillPathRefused = errors.New("a directory on the skill's path (in the agent home or in the skill's source) is a symbolic link or not a directory; replace it with a real directory")

// skillsDirSource is what harnessSkillsDir reads a skills directory from:
// an api.Harness, or entrySkills for a harness-config entry.
type skillsDirSource interface{ SkillsDir() string }

// entrySkills is the skills directory of the harness a harness-config
// entry resolves to (harness.SkillsDirForEntry), for a caller that has the
// entry but no harness.
type entrySkills struct{ entry config.HarnessConfigEntry }

func (e entrySkills) SkillsDir() string {
	return harness.SkillsDirForEntry(e.entry)
}

// harnessSkillsDir returns h's skills directory, slash separated and
// relative to the agent home, or "" when h has none. It is the only way
// this package gets a skills directory: the value comes from a
// harness-config (possibly bundled by a template) or settings, so one that
// is not a path inside the home (config.IsHomeRelPath) is
// errSkillsDirInvalid rather than a directory outside it.
func harnessSkillsDir(h skillsDirSource) (string, error) {
	dir := h.SkillsDir()
	if dir == "" {
		return "", nil
	}
	if !config.IsHomeRelPath(dir) {
		return "", errSkillsDirInvalid
	}
	return filepath.ToSlash(filepath.Clean(dir)), nil
}

// skillRel is the path, relative to the agent home, of the skill name in
// skillsDir.
func skillRel(skillsDir, name string) string { return path.Join(skillsDir, name) }

// homeSkillError maps an error from installing a skill into the agent
// home to the reported error: a limit, or a directory on the skill's path
// that is a link or not a directory, gets a fixed text that names no path.
func homeSkillError(name string, err error) error {
	var le *agenthome.LimitError
	switch {
	case errors.As(err, &le):
		return fmt.Errorf("skill %s exceeds the agent home limit of %s; it was not installed", name, le.Limit)
	case errors.Is(err, agenthome.ErrLinkComponent), errors.Is(err, agenthome.ErrNotDirectory):
		return errSkillPathRefused
	}
	return err
}

// localSkillProvenance records where a local skill in the agent home came
// from during provisioning: its scope ("harness-config", "template", or
// "platform") and its source revision (the harness-config revision, the
// template content hash / revision, or the scion binary version for embedded
// platform skills).
type localSkillProvenance struct {
	Scope    string
	Revision string
}

type localSkillProvenanceKey struct{}

// contextWithLocalSkillProvenance attaches per-skill provenance for local
// skills to ctx so installSkillsIntoHome can stamp ResolvedVersion and Scope
// on local entries in resolved-skills.json.
func contextWithLocalSkillProvenance(ctx context.Context, prov map[string]localSkillProvenance) context.Context {
	if len(prov) == 0 {
		return ctx
	}
	return context.WithValue(ctx, localSkillProvenanceKey{}, prov)
}

// localSkillProvenanceFromContext retrieves the local skill provenance map
// from ctx, or nil when none was attached.
func localSkillProvenanceFromContext(ctx context.Context) map[string]localSkillProvenance {
	prov, _ := ctx.Value(localSkillProvenanceKey{}).(map[string]localSkillProvenance)
	return prov
}

// readHomeResolvedSkillsRecord reads .scion/resolved-skills.json from
// agentHome without following symbolic links. It returns nil when the file is
// missing, linked, exceeds skillTreeLimits.MaxBytes, or cannot be parsed.
func readHomeResolvedSkillsRecord(agentHome string) *SkillResolutionRecord {
	home, err := agenthome.Open(agentHome)
	if err != nil {
		return nil
	}
	defer func() { _ = home.Close() }()
	data, err := home.ReadFile(path.Join(".scion", resolvedSkillsInputName), skillTreeLimits.MaxBytes)
	if err != nil {
		return nil
	}
	var rec SkillResolutionRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil
	}
	return &rec
}

// carryForwardLocalSkillProvenance preserves Scope and ResolvedVersion on
// local entries in current when prior recorded the same skill as Source=="local"
// with an identical non-empty ContentHash. Entries whose content changed or
// that had no matching prior local record keep empty provenance.
func carryForwardLocalSkillProvenance(prior, current *SkillResolutionRecord) {
	if prior == nil || current == nil {
		return
	}
	prevByName := make(map[string]SkillResolutionEntry, len(prior.Skills))
	for _, entry := range prior.Skills {
		if entry.Source == "local" && entry.ContentHash != "" {
			prevByName[entry.Name] = entry
		}
	}
	if len(prevByName) == 0 {
		return
	}
	for i := range current.Skills {
		entry := &current.Skills[i]
		if entry.Source != "local" || entry.ContentHash == "" {
			continue
		}
		if prev, ok := prevByName[entry.Name]; ok && prev.ContentHash == entry.ContentHash {
			entry.Scope = prev.Scope
			entry.ResolvedVersion = prev.ResolvedVersion
		}
	}
}

// homeLocalSkills lists the skills already in skillsDir of the agent home,
// except the names in skip, as resolution entries with source "local".
// Each skill directory is walked without following symbolic links to compute
// its sorted file list and v1 content hash (transfer.ComputeContentHashV1),
// matching registry skills. When provenance carries a source scope or
// revision for a skill name, those fields are recorded on the entry as well.
//
// The listing follows no link (agenthome.Home.ReadDir): only a real
// directory is a skill, a hidden name is not, and neither is an Agent
// Plugins bundle (a regular-file plugin.json at its top, which the harness
// loads as a plugin). A missing skills directory lists none; a linked one
// is errSkillPathRefused.
func homeLocalSkills(home *agenthome.Home, skillsDir string, skip map[string]bool, provenance map[string]localSkillProvenance) ([]SkillResolutionEntry, error) {
	if skillsDir == "" {
		return nil, nil
	}
	infos, err := home.ReadDir(skillsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, homeSkillError("", err)
	}
	var out []SkillResolutionEntry
	for _, fi := range infos {
		name := fi.Name()
		if !fi.IsDir() || strings.HasPrefix(name, ".") || skip[name] {
			continue
		}
		rel := skillRel(skillsDir, name)
		if m, err := home.Lstat(path.Join(rel, agentplugin.ManifestFile)); err == nil && m.Mode().IsRegular() {
			continue
		}
		files, contentHash, ok := hashLocalTree(home, rel, skillTreeLimits)
		if !ok {
			slog.Warn("skipping content hash for local skill: tree limits exceeded or unreadable", "skill", name)
		}
		entry := SkillResolutionEntry{
			Name:          name,
			ContentHash:   contentHash,
			InstalledPath: rel,
			Source:        "local",
			Files:         files,
		}
		if prov, hasProv := provenance[name]; hasProv {
			entry.ResolvedVersion = prov.Revision
			entry.Scope = prov.Scope
		}
		out = append(out, entry)
	}
	return out, nil
}

// isSkippableLocalSkillEntryErr reports whether an error reading an entry
// inside a local skill directory is one of the expected non-regular, vanished,
// or link-refusal cases that tree copying also skips. Other errors (such as
// EACCES, EIO, or dirfd.ErrTooLarge) fail the hash walk so the skill is left
// unhashed rather than recording a partial hash.
func isSkippableLocalSkillEntryErr(err error) bool {
	return errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, dirfd.ErrNotSingleLinkRegular) ||
		errors.Is(err, syscall.ELOOP) ||
		errors.Is(err, agenthome.ErrLinkComponent) ||
		errors.Is(err, agenthome.ErrNotDirectory)
}

// hashLocalTree walks rootRel inside home without following symbolic links,
// hashing every regular file (skipping SkipCopyName entries, links, special
// files, and multi-link files) within lim. It returns the sorted FileEntry
// list, the v1 bundle content hash (transfer.ComputeContentHashV1), and
// whether the walk completed within limits.
func hashLocalTree(home *agenthome.Home, rootRel string, lim agenthome.Limits) ([]FileEntry, string, bool) {
	var (
		fileEntries   []FileEntry
		transferFiles []transfer.FileInfo
		entriesCount  int
		totalBytes    int64
	)

	var walk func(dirRel, prefix string, depth int) bool
	walk = func(dirRel, prefix string, depth int) bool {
		if lim.MaxDepth > 0 && depth > lim.MaxDepth {
			return false
		}
		infos, err := home.ReadDir(dirRel)
		if err != nil {
			// A subdirectory that vanished or was swapped for a link or
			// non-directory mid-walk is skipped; any other error (or any
			// failure on the root itself) leaves the skill unhashed.
			return prefix != "" && isSkippableLocalSkillEntryErr(err)
		}
		for _, fi := range infos {
			name := fi.Name()
			if agenthome.SkipCopyName(name, fi.IsDir()) {
				continue
			}
			entriesCount++
			if lim.MaxFiles > 0 && entriesCount > lim.MaxFiles {
				return false
			}
			relInRoot := name
			if prefix != "" {
				relInRoot = path.Join(prefix, name)
			}
			fullRel := path.Join(dirRel, name)
			switch {
			case fi.IsDir():
				if !walk(fullRel, relInRoot, depth+1) {
					return false
				}
			case fi.Mode().IsRegular():
				maxRead := lim.MaxBytes - totalBytes
				if lim.MaxBytes <= 0 {
					maxRead = 0
				} else if maxRead < 0 {
					return false
				}
				data, err := home.ReadFile(fullRel, maxRead)
				if err != nil {
					if isSkippableLocalSkillEntryErr(err) {
						continue
					}
					return false
				}
				totalBytes += int64(len(data))
				if lim.MaxBytes > 0 && totalBytes > lim.MaxBytes {
					return false
				}
				h := transfer.HashBytes(data)
				fileEntries = append(fileEntries, FileEntry{Path: relInRoot, Hash: h})
				transferFiles = append(transferFiles, transfer.FileInfo{Path: relInRoot, Hash: h})
			}
		}
		return true
	}

	if !walk(rootRel, "", 0) {
		return nil, "", false
	}
	slices.SortFunc(fileEntries, func(a, b FileEntry) int {
		return strings.Compare(a.Path, b.Path)
	})
	return fileEntries, transfer.ComputeContentHashV1(transferFiles), true
}

// collectLocalSkillProvenance maps each local skill directory name to its
// source scope and revision in provisioning precedence order:
// harness-config home/ -> template home/ (base to child) -> template skills/
// (base to child) -> freshly injected embedded platform skills.
func collectLocalSkillProvenance(
	hcDir *config.HarnessConfigDir,
	hcRevision string,
	chain []*config.Template,
	skillsDir string,
	installedPlatformSkills map[string]bool,
) map[string]localSkillProvenance {
	if skillsDir == "" {
		return nil
	}
	prov := map[string]localSkillProvenance{}

	if hcDir != nil {
		if names := listSkillDirNames(hcDir.OpenDir, path.Join("home", skillsDir)); len(names) > 0 {
			rev := hcRevision
			if rev == "" && hcDir.Path != "" {
				rev = config.ComputeHarnessConfigRevision(hcDir.Path)
			}
			for _, name := range names {
				prov[name] = localSkillProvenance{Scope: "harness-config", Revision: rev}
			}
		}
	}

	tplRevs := make(map[*config.Template]string, len(chain))
	getTemplateRev := func(tpl *config.Template) string {
		if rev, ok := tplRevs[tpl]; ok {
			return rev
		}
		rev := templateRevision(tpl)
		tplRevs[tpl] = rev
		return rev
	}

	// Step 2: template home/<skillsDir> (base first, later overrides earlier).
	for _, tpl := range chain {
		for _, name := range listSkillDirNames(tpl.OpenDir, path.Join("home", skillsDir)) {
			prov[name] = localSkillProvenance{Scope: "template", Revision: getTemplateRev(tpl)}
		}
	}
	// Step 3: template skills/ (base first, later overrides earlier and home/).
	for _, tpl := range chain {
		for _, name := range listSkillDirNames(tpl.OpenDir, templateSkillsDirName) {
			prov[name] = localSkillProvenance{Scope: "template", Revision: getTemplateRev(tpl)}
		}
	}

	// Step 3a2: freshly injected embedded platform skills.
	if len(installedPlatformSkills) > 0 {
		platRev := platformSkillsRevision()
		for name := range installedPlatformSkills {
			prov[name] = localSkillProvenance{Scope: "platform", Revision: platRev}
		}
	}

	if len(prov) == 0 {
		return nil
	}
	return prov
}

// listSkillDirNames lists non-hidden, non-plugin skill directory names under
// dirRel inside the directory returned by openDir, without following links.
func listSkillDirNames(openDir func() (*agenthome.Home, error), dirRel string) []string {
	src, err := openDir()
	if err != nil {
		return nil
	}
	defer func() { _ = src.Close() }()
	entries, err := src.ReadDir(dirRel)
	if err != nil {
		return nil
	}
	var names []string
	for _, fi := range entries {
		name := fi.Name()
		if !fi.IsDir() || strings.HasPrefix(name, ".") || agenthome.SkipCopyName(name, true) {
			continue
		}
		if m, err := src.Lstat(path.Join(dirRel, name, agentplugin.ManifestFile)); err == nil && m.Mode().IsRegular() {
			continue
		}
		names = append(names, name)
	}
	return names
}

// templateRevision returns a revision string for tpl: for templates loaded
// from a content-addressed hub cache, it returns the directory's canonical
// cache content hash (filepath.Base(tpl.Path)); for local (non-cached)
// templates, it computes a local-only revision by walking the template tree
// safely through tpl.OpenDir via hashLocalTree (ComputeContentHashV1 with
// SkipCopyName exclusions, bounded by skillTreeLimits). Local-only revisions
// therefore use the v1 content-hash algorithm rather than the hub's v2
// template manifest hash, and return "" if the template exceeds
// skillTreeLimits or cannot be read.
func templateRevision(tpl *config.Template) string {
	if tpl == nil || tpl.Path == "" {
		return ""
	}
	if base := filepath.Base(tpl.Path); transfer.IsContentHash(base) {
		return base
	}
	src, err := tpl.OpenDir()
	if err != nil {
		return ""
	}
	defer func() { _ = src.Close() }()
	_, rev, ok := hashLocalTree(src, ".", skillTreeLimits)
	if !ok {
		return ""
	}
	return rev
}

// platformSkillsRevision returns the scion build version for embedded
// platform skills, or "" when no version/commit was embedded in the binary.
func platformSkillsRevision() string {
	v := version.Short()
	if v == "" || v == "unknown" {
		return ""
	}
	return v
}

// templateSkillsDirName is the fixed skills directory of a template.
const templateSkillsDirName = "skills"

// installTemplateSkills installs the skills of each template in chain
// (base first) into skillsDir of the agent home and returns the names of
// the skill directories the chain provides. Each skill directory is
// installed as a unit (InstallTreeFrom), so a later template's skill
// replaces an earlier template's skill of the same name as a whole; a
// loose regular file in a template's skills/ is copied as a file.
//
// A template is read from the trusted directory it was found from
// (config.Template.OpenDir): a template whose directory path, or whose
// skills/, is a symbolic link or sits below one is skipped with a warning
// naming the template, never followed. Inside skills/, links, special
// files and multi-link files are skipped too.
func installTemplateSkills(agentHome string, chain []*config.Template, skillsDir string) (map[string]bool, error) {
	home, err := agenthome.Open(agentHome)
	if err != nil {
		return nil, err
	}
	defer func() { _ = home.Close() }()
	names := map[string]bool{}
	for _, tpl := range chain {
		if err := installOneTemplateSkills(home, tpl, skillsDir, names); err != nil {
			return nil, err
		}
	}
	return names, nil
}

func installOneTemplateSkills(home *agenthome.Home, tpl *config.Template, skillsDir string, names map[string]bool) error {
	src, err := tpl.OpenDir()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case isLinkRefusal(err):
		slog.Warn("Skipping the skills of a template: a directory on its path is a symbolic link or not a directory", "template", templateRef(tpl))
		return nil
	case err != nil:
		return fmt.Errorf("failed to open template %s: %w", templateRef(tpl), err)
	}
	defer func() { _ = src.Close() }()
	entries, err := src.ReadDir(templateSkillsDirName)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case isLinkRefusal(err):
		slog.Warn("Skipping a template skills directory that is a symbolic link or not a directory", "template", templateRef(tpl))
		return nil
	case err != nil:
		return fmt.Errorf("failed to read template skills %s: %w", templateRef(tpl), err)
	}
	for _, e := range entries {
		name := e.Name()
		srcRel := path.Join(templateSkillsDirName, name)
		rel := skillRel(skillsDir, name)
		switch {
		case e.IsDir():
			if agenthome.SkipCopyName(name, true) {
				continue
			}
			names[name] = true
			if err := home.InstallTreeFrom(src, srcRel, rel, skillTreeLimits); err != nil {
				return fmt.Errorf("failed to copy template skill %s from %s: %w", name, templateRef(tpl), homeSkillError(name, err))
			}
		case e.Mode().IsRegular():
			if agenthome.SkipCopyName(name, false) {
				continue
			}
			data, mode, err := src.ReadFileMode(srcRel, skillTreeLimits.MaxBytes)
			if errors.Is(err, dirfd.ErrNotSingleLinkRegular) || errors.Is(err, syscall.ELOOP) {
				// Replaced by a link or hard-linked since the listing:
				// skipped like any link in the source.
				continue
			}
			if err != nil {
				return fmt.Errorf("failed to read template skills file %s from %s: %w", name, templateRef(tpl), err)
			}
			if err := home.MkdirAll(skillsDir, 0o755); err != nil {
				return homeSkillError(name, err)
			}
			if err := home.WriteFile(rel, data, agenthome.CopyFileMode(mode)); err != nil {
				return fmt.Errorf("failed to copy template skills file %s from %s: %w", name, templateRef(tpl), homeSkillError(name, err))
			}
		}
	}
	return nil
}
