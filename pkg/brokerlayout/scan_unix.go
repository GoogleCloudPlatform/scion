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

//go:build unix

package brokerlayout

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

const (
	// maxMarkerBytes bounds retired .scion marker file reads (§5.1).
	maxMarkerBytes int64 = 64 * 1024
	// maxWorkspaceRecordBytes bounds broker-workspaces/<slug> reads.
	maxWorkspaceRecordBytes int64 = 4096
)

// scanOnlyOptions opens directories with O_NOFOLLOW and type checks enabled,
// while disabling ownership/permission refusal so the scanner can fstat and
// classify offending modes and owners (§4.2).
var scanOnlyOptions = scionfs.Options{
	Policy:       scionfs.TrustPolicy{},
	MaxReadBytes: maxMarkerBytes,
}

// markerReadOptions enforces single-link, current-user-owned regular-file reads
// bounded at 64 KiB without rejecting group-writable files (which may exist
// under umask 0002).
var markerReadOptions = scionfs.Options{
	Policy: scionfs.TrustPolicy{
		RequireOwnedByCurrentUser: true,
		RequireSingleLink:         true,
	},
	MaxReadBytes: maxMarkerBytes,
}

// Scan performs a read-only audit of all private-state roots (§4.1), retired
// regular-file .scion project markers (§5.1), and bare-root debris (§7.3)
// under globalDir. It never modifies disk state.
func Scan(globalDir string) (*Report, error) {
	return scan(globalDir, false, "")
}

// ScanScope performs a read-only audit limited to host-wide roots plus the
// single projectSlug (or global-project agents when projectSlug == ""). Used
// by the Runtime Broker's launch-time re-check (§6.1).
func ScanScope(globalDir, projectSlug string) (*Report, error) {
	return scan(globalDir, true, projectSlug)
}

func scan(globalDir string, scoped bool, projectSlug string) (*Report, error) {
	if globalDir == "" {
		return nil, fmt.Errorf("broker layout scan: empty globalDir")
	}
	cleanGlobal := filepath.Clean(globalDir)
	rep := &Report{}

	// If globalDir itself does not exist yet (fresh install), there is nothing
	// to audit or migrate.
	parentDir := filepath.Dir(cleanGlobal)
	baseName := filepath.Base(cleanGlobal)

	euid := uint32(os.Geteuid())
	upgCache := make(map[uint32]bool)
	checkUPG := func(gid uint32) bool {
		if v, ok := upgCache[gid]; ok {
			return v
		}
		v := isProvenUPG(euid, gid)
		upgCache[gid] = v
		return v
	}

	gDir, err := scionfs.OpenBelow(parentDir, baseName, scanOnlyOptions)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return rep, nil
		}
		if errors.Is(err, scionfs.ErrSymlink) || errors.Is(err, scionfs.ErrNotDirectory) {
			rep.Findings = append(rep.Findings, Finding{
				Kind:        KindPrivateStateMode,
				Disposition: Unrepairable,
				Reason:      ReasonNotDirectory,
				Path:        cleanGlobal,
				Root:        ".",
				Scope:       ScopeHost,
				Remediation: fmt.Sprintf("replace non-directory %s with a real directory (mode 0755)", shellQuote(cleanGlobal)),
			})
			return rep, nil
		}
		if errors.Is(err, fs.ErrPermission) {
			rep.Findings = append(rep.Findings, classifyUnopenableDir(cleanGlobal, ".", ScopeHost, euid, nil))
			return rep, nil
		}
		return nil, fmt.Errorf("broker layout scan: open %s: %w", cleanGlobal, err)
	}
	defer func() { _ = gDir.Close() }()

	s := &scanner{
		globalDir:   cleanGlobal,
		gDir:        gDir,
		euid:        euid,
		checkUPG:    checkUPG,
		scoped:      scoped,
		projectSlug: projectSlug,
		report:      rep,
	}

	// 1. Audit globalDir itself (".").
	s.auditOpenDir(gDir, cleanGlobal, ".", 0, ScopeHost)

	// 2. Audit remaining private-state roots (§4.1 / phase0-audit-11164.md §2.2).
	s.auditProjectConfigs()
	s.auditSelfOnly("broker-workspaces")
	s.auditProjects()
	s.auditAgents()
	s.auditSelfOnly("launch-markers")
	s.auditSelfOnly("harness-configs")
	s.auditPlugins()
	s.auditCache()

	return rep, nil
}

type scanner struct {
	globalDir   string
	gDir        *scionfs.Dir
	euid        uint32
	checkUPG    func(gid uint32) bool
	scoped      bool
	projectSlug string
	report      *Report
}

func (s *scanner) openAndAudit(parent *scionfs.Dir, rel, fullPath, root string, maxDepth int, scope Scope) (*scionfs.Dir, bool) {
	d, err := parent.OpenDir(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false
		}
		if errors.Is(err, scionfs.ErrSymlink) || errors.Is(err, scionfs.ErrNotDirectory) {
			s.report.Findings = append(s.report.Findings, Finding{
				Kind:        KindPrivateStateMode,
				Disposition: Unrepairable,
				Reason:      ReasonNotDirectory,
				Path:        fullPath,
				Root:        root,
				Scope:       scope,
				Remediation: fmt.Sprintf("replace symlink or non-directory at %s with a real directory", shellQuote(fullPath)),
			})
			return nil, false
		}
		// Fail closed on EACCES or other open errors (e.g. foreign-owned 0700
		// or owner-0000 directories) by falling back to Lstat on parent.
		info, _ := parent.Lstat(rel)
		s.report.Findings = append(s.report.Findings, classifyUnopenableDir(fullPath, root, scope, s.euid, info))
		return nil, false
	}
	s.auditOpenDir(d, fullPath, root, maxDepth, scope)
	return d, true
}

func classifyUnopenableDir(fullPath, root string, scope Scope, euid uint32, info fs.FileInfo) Finding {
	if info == nil {
		info, _ = os.Lstat(fullPath)
	}
	if info != nil {
		if st, ok := info.Sys().(*unix.Stat_t); ok && st.Uid != euid {
			return Finding{
				Kind:        KindPrivateStateMode,
				Disposition: Unrepairable,
				Reason:      ReasonForeignOwner,
				Path:        fullPath,
				Root:        root,
				Scope:       scope,
				Remediation: fmt.Sprintf("verify ownership of %s (owned by uid %d, broker runs as uid %d) and chown to the broker user if appropriate", shellQuote(fullPath), st.Uid, euid),
				uid:         st.Uid,
				gid:         st.Gid,
				mode:        uint32(st.Mode & 0o7777),
			}
		}
	}
	return Finding{
		Kind:        KindPrivateStateMode,
		Disposition: Unrepairable,
		Reason:      ReasonUnreadable,
		Path:        fullPath,
		Root:        root,
		Scope:       scope,
		Remediation: fmt.Sprintf("restore owner read/search permissions on %s: chmod u+rx %s", shellQuote(fullPath), shellQuote(fullPath)),
	}
}

func (s *scanner) auditOpenDir(d *scionfs.Dir, fullPath, root string, maxDepth int, scope Scope) {
	info, err := d.Lstat(".")
	if err != nil {
		return
	}
	st, ok := info.Sys().(*unix.Stat_t)
	if !ok {
		return
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindPrivateStateMode,
			Disposition: Unrepairable,
			Reason:      ReasonNotDirectory,
			Path:        fullPath,
			Root:        root,
			Scope:       scope,
			Remediation: fmt.Sprintf("replace non-directory at %s with a real directory", shellQuote(fullPath)),
		})
		return
	}

	mode := uint32(st.Mode & 0o7777)
	rootPath := s.globalDir
	if root != "." {
		rootPath = filepath.Join(s.globalDir, root)
	}

	// §4.2 classification table (order matters: foreign_owner -> world_writable -> group_writable).
	if st.Uid != s.euid {
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindPrivateStateMode,
			Disposition: Unrepairable,
			Reason:      ReasonForeignOwner,
			Path:        fullPath,
			Root:        root,
			Scope:       scope,
			Remediation: fmt.Sprintf("verify ownership of %s (owned by uid %d, broker runs as uid %d) and chown to the broker user if appropriate", shellQuote(fullPath), st.Uid, s.euid),
			uid:         st.Uid,
			gid:         st.Gid,
			mode:        mode,
		})
		return
	}

	if mode&0o002 != 0 {
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindPrivateStateMode,
			Disposition: Unrepairable,
			Reason:      ReasonWorldWritable,
			Path:        fullPath,
			Root:        root,
			Scope:       scope,
			Remediation: fmt.Sprintf("inspect %s for untrusted files, then run: chmod o-w %s", shellQuote(fullPath), shellQuote(fullPath)),
			uid:         st.Uid,
			gid:         st.Gid,
			mode:        mode,
		})
		return
	}

	if mode&0o020 != 0 {
		if s.checkUPG(st.Gid) {
			s.report.Findings = append(s.report.Findings, Finding{
				Kind:        KindPrivateStateMode,
				Disposition: Repairable,
				Reason:      ReasonGroupWritableUPG,
				Path:        fullPath,
				Root:        root,
				Scope:       scope,
				Remediation: fmt.Sprintf("chmod g-w %s", shellQuote(fullPath)),
				uid:         st.Uid,
				gid:         st.Gid,
				mode:        mode,
			})
		} else {
			s.report.Findings = append(s.report.Findings, Finding{
				Kind:        KindPrivateStateMode,
				Disposition: Unrepairable,
				Reason:      ReasonGroupWritableShared,
				Path:        fullPath,
				Root:        root,
				Scope:       scope,
				Remediation: fmt.Sprintf(`find %s -maxdepth %d -type d -user "$(id -u)" -perm -g+w -exec chmod g-w {} +`, shellQuote(rootPath), maxDepth),
				uid:         st.Uid,
				gid:         st.Gid,
				mode:        mode,
			})
		}
	}
}

func (s *scanner) auditSelfOnly(root string) {
	fullPath := filepath.Join(s.globalDir, root)
	if d, ok := s.openAndAudit(s.gDir, root, fullPath, root, 0, ScopeHost); ok {
		_ = d.Close()
	}
}

// auditProjectConfigs audits:
//
//	project-configs (ScopeHost)
//	project-configs/* (ScopeProject)
//	project-configs/*/shared-dirs (ScopeProject; never descends into shared-dirs/*)
//	project-configs/*/.scion (ScopeProject)
//	project-configs/*/.scion/{agents,templates,launch-markers} (ScopeProject)
//	project-configs/*/.scion/agents/* (ScopeProject)
//	project-configs/*/.scion/agents/*/harness-inputs (ScopeProject)
//
// Pruning invariant: NEVER descends into home, workspace, worktrees, or shared-dirs/*.
func (s *scanner) auditProjectConfigs() {
	const root = config.ProjectConfigsDir
	rootPath := filepath.Join(s.globalDir, root)
	pcDir, ok := s.openAndAudit(s.gDir, root, rootPath, root, 5, ScopeHost)
	if !ok {
		return
	}
	defer func() { _ = pcDir.Close() }()

	if s.scoped && s.projectSlug == "" {
		// Global-project scoped launch only needs host-wide project-configs self.
		return
	}

	entries, err := pcDir.ReadDir(".")
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		slug := config.ExtractSlugFromExternalDir(name)
		if s.scoped && slug != s.projectSlug {
			continue
		}
		scope := ScopeHost
		if slug != "" {
			scope = ScopeProject(slug)
		}
		projCfgPath := filepath.Join(rootPath, name)
		entryDir, ok := s.openAndAudit(pcDir, name, projCfgPath, root, 5, scope)
		if !ok {
			continue
		}

		// */shared-dirs (stop here; never descend into shared-dirs/*).
		if sdDir, ok := s.openAndAudit(entryDir, "shared-dirs", filepath.Join(projCfgPath, "shared-dirs"), root, 5, scope); ok {
			_ = sdDir.Close()
		}

		// */.scion
		dotScionPath := filepath.Join(projCfgPath, config.DotScion)
		if dotScionDir, ok := s.openAndAudit(entryDir, config.DotScion, dotScionPath, root, 5, scope); ok {
			// */.scion/templates and */.scion/launch-markers (self only).
			for _, sub := range []string{"templates", "launch-markers"} {
				if subDir, ok := s.openAndAudit(dotScionDir, sub, filepath.Join(dotScionPath, sub), root, 5, scope); ok {
					_ = subDir.Close()
				}
			}

			// */.scion/agents, */.scion/agents/*, */.scion/agents/*/harness-inputs.
			agentsPath := filepath.Join(dotScionPath, "agents")
			if agentsDir, ok := s.openAndAudit(dotScionDir, "agents", agentsPath, root, 5, scope); ok {
				if agentEntries, err := agentsDir.ReadDir("."); err == nil {
					for _, ae := range agentEntries {
						aName := ae.Name()
						if strings.HasPrefix(aName, ".") {
							continue
						}
						aPath := filepath.Join(agentsPath, aName)
						if aDir, ok := s.openAndAudit(agentsDir, aName, aPath, root, 5, scope); ok {
							hiPath := filepath.Join(aPath, config.HarnessInputsRecordDirName)
							if hiDir, ok := s.openAndAudit(aDir, config.HarnessInputsRecordDirName, hiPath, root, 5, scope); ok {
								_ = hiDir.Close()
							}
							_ = aDir.Close()
						}
					}
				}
				_ = agentsDir.Close()
			}
			_ = dotScionDir.Close()
		}
		_ = entryDir.Close()
	}
}

// auditProjects audits:
//
//	projects (ScopeHost)
//	projects/* (ScopeProject)
//	retired regular-file projects/*/.scion markers (§5.1)
//	bare-root debris projects/*/agents (§7.3)
func (s *scanner) auditProjects() {
	const root = config.ProjectsDir
	rootPath := filepath.Join(s.globalDir, root)
	projectsDir, ok := s.openAndAudit(s.gDir, root, rootPath, root, 1, ScopeHost)
	if !ok {
		return
	}
	defer func() { _ = projectsDir.Close() }()

	if s.scoped {
		if s.projectSlug == "" {
			return
		}
		s.auditProjectEntry(projectsDir, rootPath, s.projectSlug)
		return
	}

	entries, err := projectsDir.ReadDir(".")
	if err != nil {
		return
	}
	for _, entry := range entries {
		slug := entry.Name()
		if strings.HasPrefix(slug, ".") {
			continue
		}
		s.auditProjectEntry(projectsDir, rootPath, slug)
	}
}

func (s *scanner) auditProjectEntry(projectsDir *scionfs.Dir, projectsRootPath, slug string) {
	projPath := filepath.Join(projectsRootPath, slug)
	scope := ScopeProject(slug)
	beforeFindings := len(s.report.Findings)
	projDir, ok := s.openAndAudit(projectsDir, slug, projPath, config.ProjectsDir, 1, scope)
	if !ok {
		return
	}
	defer func() { _ = projDir.Close() }()

	// Never trust or classify a retired marker as Repairable inside an
	// unrepairable (foreign_owner, world_writable, group_writable_shared)
	// projects/<slug> directory, where an untrusted actor may have planted it.
	projDirUnrepairable := false
	for _, f := range s.report.Findings[beforeFindings:] {
		if f.Kind == KindPrivateStateMode && f.Disposition == Unrepairable {
			projDirUnrepairable = true
			break
		}
	}

	// Classify retired .scion marker if present (§5.1).
	markerMigratesOrRedundant := false
	if !projDirUnrepairable {
		markerMigratesOrRedundant = s.auditRetiredMarker(projDir, projPath, slug)
	}

	// Check for bare-root debris: projects/<slug>/agents/<agent>/ exists when
	// the project resolves (or will resolve after migration) to an external
	// config dir (§7.3).
	if agentsDir, err := projDir.OpenDir("agents"); err == nil {
		resolvesExternal := markerMigratesOrRedundant
		if !resolvesExternal {
			if recID, exists, rerr := s.readWorkspaceRecord(slug); rerr == nil && exists && config.ValidateProjectID(recID) == nil {
				resolvesExternal = true
			}
		}
		if resolvesExternal {
			if entries, rerr := agentsDir.ReadDir("."); rerr == nil {
				var agentNames []string
				for _, entry := range entries {
					name := entry.Name()
					if strings.HasPrefix(name, ".") {
						continue
					}
					if info, lerr := agentsDir.Lstat(name); lerr == nil && info.IsDir() {
						agentNames = append(agentNames, name)
					}
				}
				sort.Strings(agentNames)
				for _, agentName := range agentNames {
					debrisPath := filepath.Join(projPath, "agents", agentName)
					s.report.Findings = append(s.report.Findings, Finding{
						Kind:        KindBareRootDebris,
						Disposition: Advisory,
						Reason:      ReasonBareRootDebris,
						Path:        debrisPath,
						Root:        config.ProjectsDir,
						Scope:       scope,
						Remediation: fmt.Sprintf("after confirming the agent was re-created, rm -rf -- %s", shellQuote(debrisPath)),
					})
				}
			}
		}
		_ = agentsDir.Close()
	}
}

// auditRetiredMarker classifies <globalDir>/projects/<slug>/.scion per §5.1.
// Returns true if the marker is Repairable (marker_migratable or marker_redundant).
func (s *scanner) auditRetiredMarker(projDir *scionfs.Dir, projPath, slug string) bool {
	markerPath := filepath.Join(projPath, config.DotScion)
	scope := ScopeProject(slug)

	info, err := projDir.Lstat(config.DotScion)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false
		}
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindRetiredMarker,
			Disposition: Unrepairable,
			Reason:      ReasonUnreadable,
			Path:        markerPath,
			Root:        config.ProjectsDir,
			Scope:       scope,
			Remediation: fmt.Sprintf("inspect permissions on %s (lstat failed: %v)", shellQuote(markerPath), err),
		})
		return false
	}
	if info.IsDir() {
		return false
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindRetiredMarker,
			Disposition: Unrepairable,
			Reason:      ReasonMarkerSymlink,
			Path:        markerPath,
			Root:        config.ProjectsDir,
			Scope:       scope,
			Remediation: fmt.Sprintf("inspect and remove unexpected symlink %s", shellQuote(markerPath)),
		})
		return false
	}
	if !info.Mode().IsRegular() {
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindRetiredMarker,
			Disposition: Unrepairable,
			Reason:      ReasonMarkerType,
			Path:        markerPath,
			Root:        config.ProjectsDir,
			Scope:       scope,
			Remediation: fmt.Sprintf("inspect and remove non-regular file %s", shellQuote(markerPath)),
		})
		return false
	}

	// Read regular file through scionfs with bounded 64 KiB and RequireSingleLink.
	markerDir, err := scionfs.OpenBelow(filepath.Dir(s.globalDir), filepath.ToSlash(filepath.Join(filepath.Base(s.globalDir), config.ProjectsDir, slug)), markerReadOptions)
	if err != nil {
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindRetiredMarker,
			Disposition: Unrepairable,
			Reason:      ReasonMarkerUnparseable,
			Path:        markerPath,
			Root:        config.ProjectsDir,
			Scope:       scope,
			Remediation: fmt.Sprintf("inspect marker file %s (could not open safely: %v)", shellQuote(markerPath), err),
		})
		return false
	}
	raw, readErr := markerDir.ReadFile(config.DotScion)
	_ = markerDir.Close()
	if readErr != nil {
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindRetiredMarker,
			Disposition: Unrepairable,
			Reason:      ReasonMarkerUnparseable,
			Path:        markerPath,
			Root:        config.ProjectsDir,
			Scope:       scope,
			Remediation: fmt.Sprintf("inspect marker file %s (unreadable, hard-linked, or >64 KiB)", shellQuote(markerPath)),
		})
		return false
	}

	marker, parseOK := parseRetiredMarkerReadOnly(raw)
	if !parseOK || marker.ProjectID == "" || marker.ProjectSlug == "" {
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindRetiredMarker,
			Disposition: Unrepairable,
			Reason:      ReasonMarkerUnparseable,
			Path:        markerPath,
			Root:        config.ProjectsDir,
			Scope:       scope,
			Remediation: fmt.Sprintf("inspect invalid retired marker %s and remove it or repair its project-id/project-slug", shellQuote(markerPath)),
		})
		return false
	}

	if err := config.ValidateProjectID(marker.ProjectID); err != nil {
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindRetiredMarker,
			Disposition: Unrepairable,
			Reason:      ReasonMarkerInvalidID,
			Path:        markerPath,
			Root:        config.ProjectsDir,
			Scope:       scope,
			Remediation: fmt.Sprintf("inspect marker %s: invalid project-id %q", shellQuote(markerPath), marker.ProjectID),
		})
		return false
	}

	if marker.ProjectSlug != slug {
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindRetiredMarker,
			Disposition: Unrepairable,
			Reason:      ReasonMarkerSlugMismatch,
			Path:        markerPath,
			Root:        config.ProjectsDir,
			Scope:       scope,
			Remediation: fmt.Sprintf("inspect marker %s: project-slug %q does not match directory name %q", shellQuote(markerPath), marker.ProjectSlug, slug),
		})
		return false
	}

	if !isSinglePathElement(slug) || !marker.HasCanonicalDirName() {
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindRetiredMarker,
			Disposition: Unrepairable,
			Reason:      ReasonMarkerNoncanonical,
			Path:        markerPath,
			Root:        config.ProjectsDir,
			Scope:       scope,
			Remediation: fmt.Sprintf("inspect marker %s: slug %q or project-id does not produce a canonical directory name", shellQuote(markerPath), slug),
		})
		return false
	}

	// Verify project-configs/<slug>__<id8>/.scion is a real directory (no symlinks).
	dirName := marker.DirName()
	cfgRel := filepath.ToSlash(filepath.Join(config.ProjectConfigsDir, dirName, config.DotScion))
	cfgDir, cfgErr := s.gDir.OpenDir(cfgRel)
	if cfgErr != nil {
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindRetiredMarker,
			Disposition: Unrepairable,
			Reason:      ReasonMarkerOrphan,
			Path:        markerPath,
			Root:        config.ProjectsDir,
			Scope:       scope,
			Remediation: fmt.Sprintf("orphaned retired marker %s has no matching directory at %s; remove the marker if the project is unused", shellQuote(markerPath), shellQuote(filepath.Join(s.globalDir, config.ProjectConfigsDir, dirName, config.DotScion))),
		})
		return false
	}
	_ = cfgDir.Close()

	// Check broker-workspaces/<slug>.
	recID, recExists, recErr := s.readWorkspaceRecord(slug)
	if recErr != nil {
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:        KindRetiredMarker,
			Disposition: Unrepairable,
			Reason:      ReasonRecordConflict,
			Path:        markerPath,
			Root:        config.ProjectsDir,
			Scope:       scope,
			Remediation: fmt.Sprintf("inspect conflicting or unreadable workspace record %s against marker %s", shellQuote(filepath.Join(s.globalDir, config.BrokerWorkspacesDir, slug)), shellQuote(markerPath)),
		})
		return false
	}
	if recExists {
		if recID != marker.ProjectID {
			s.report.Findings = append(s.report.Findings, Finding{
				Kind:        KindRetiredMarker,
				Disposition: Unrepairable,
				Reason:      ReasonRecordConflict,
				Path:        markerPath,
				Root:        config.ProjectsDir,
				Scope:       scope,
				Remediation: fmt.Sprintf("workspace record %s (%q) disagrees with marker %s (%q); reconcile before removing the marker", shellQuote(filepath.Join(s.globalDir, config.BrokerWorkspacesDir, slug)), recID, shellQuote(markerPath), marker.ProjectID),
			})
			return false
		}
		s.report.Findings = append(s.report.Findings, Finding{
			Kind:          KindRetiredMarker,
			Disposition:   Repairable,
			Reason:        ReasonMarkerRedundant,
			Path:          markerPath,
			Root:          config.ProjectsDir,
			Scope:         scope,
			Remediation:   "will be backed up and removed on next launch while broker.layout_repair is enabled",
			projectID:     marker.ProjectID,
			projectSlug:   slug,
			markerDirName: dirName,
			markerBytes:   raw,
		})
		return true
	}

	s.report.Findings = append(s.report.Findings, Finding{
		Kind:          KindRetiredMarker,
		Disposition:   Repairable,
		Reason:        ReasonMarkerMigratable,
		Path:          markerPath,
		Root:          config.ProjectsDir,
		Scope:         scope,
		Remediation:   "will be migrated to broker-workspaces on next launch while broker.layout_repair is enabled",
		projectID:     marker.ProjectID,
		projectSlug:   slug,
		markerDirName: dirName,
		markerBytes:   raw,
	})
	return true
}

// readWorkspaceRecord reads <globalDir>/broker-workspaces/<slug> read-only
// without following symlinks. Returns ("", false, nil) when broker-workspaces
// or the slug file does not exist.
func (s *scanner) readWorkspaceRecord(slug string) (id string, exists bool, err error) {
	bwDir, openErr := scionfs.OpenBelow(filepath.Dir(s.globalDir), filepath.ToSlash(filepath.Join(filepath.Base(s.globalDir), config.BrokerWorkspacesDir)), scionfs.Options{
		Policy: scionfs.TrustPolicy{
			RequireSingleLink: true,
		},
		MaxReadBytes: maxWorkspaceRecordBytes,
	})
	if openErr != nil {
		if errors.Is(openErr, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", true, openErr
	}
	defer func() { _ = bwDir.Close() }()

	data, readErr := bwDir.ReadFile(slug)
	if readErr != nil {
		if errors.Is(readErr, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", true, readErr
	}
	return strings.TrimSpace(string(data)), true, nil
}

// parseRetiredMarkerReadOnly parses a retired .scion marker YAML file without
// modifying it, accepting both canonical project-* keys and legacy marker
// keys via pkg/projectkeys.
func parseRetiredMarkerReadOnly(raw []byte) (config.ProjectMarker, bool) {
	var rawMap map[string]any
	if err := yaml.Unmarshal(raw, &rawMap); err != nil || rawMap == nil {
		return config.ProjectMarker{}, false
	}
	str := func(k string) string {
		v, ok := rawMap[k]
		if !ok || v == nil {
			return ""
		}
		s, ok := v.(string)
		if !ok {
			return ""
		}
		return strings.TrimSpace(s)
	}

	id := str("project-id")
	if id == "" {
		id = str(projectkeys.LegacyMarkerProjectIDKey)
	}
	slug := str("project-slug")
	if slug == "" {
		slug = str(projectkeys.LegacyMarkerProjectSlugKey)
	}
	name := str("project-name")
	if name == "" {
		name = str(projectkeys.LegacyMarkerProjectNameKey)
	}
	return config.ProjectMarker{
		ProjectID:   id,
		ProjectSlug: slug,
		ProjectName: name,
	}, true
}

// auditAgents audits:
//
//	agents (ScopeHost)
//	agents/* (per-agent)
//	agents/*/harness-inputs (per-agent)
//
// Pruning invariant: NEVER descends into home, workspace, or worktrees.
func (s *scanner) auditAgents() {
	const root = "agents"
	rootPath := filepath.Join(s.globalDir, root)
	agentsDir, ok := s.openAndAudit(s.gDir, root, rootPath, root, 2, ScopeHost)
	if !ok {
		return
	}
	defer func() { _ = agentsDir.Close() }()

	if s.scoped && s.projectSlug != "" {
		// Named-project launch only needs host-wide agents dir check.
		return
	}

	entries, err := agentsDir.ReadDir(".")
	if err != nil {
		return
	}
	for _, entry := range entries {
		aName := entry.Name()
		if strings.HasPrefix(aName, ".") {
			continue
		}
		aPath := filepath.Join(rootPath, aName)
		scope := ScopeAgent(aName)
		if aDir, ok := s.openAndAudit(agentsDir, aName, aPath, root, 2, scope); ok {
			hiPath := filepath.Join(aPath, config.HarnessInputsRecordDirName)
			if hiDir, ok := s.openAndAudit(aDir, config.HarnessInputsRecordDirName, hiPath, root, 2, scope); ok {
				_ = hiDir.Close()
			}
			_ = aDir.Close()
		}
	}
}

// auditPlugins audits plugins (self) and plugins/* (both ScopeHost).
func (s *scanner) auditPlugins() {
	const root = "plugins"
	rootPath := filepath.Join(s.globalDir, root)
	pDir, ok := s.openAndAudit(s.gDir, root, rootPath, root, 1, ScopeHost)
	if !ok {
		return
	}
	defer func() { _ = pDir.Close() }()

	entries, err := pDir.ReadDir(".")
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if sub, ok := s.openAndAudit(pDir, name, filepath.Join(rootPath, name), root, 1, ScopeHost); ok {
			_ = sub.Close()
		}
	}
}

// auditCache audits cache (self), cache/agent-names, and cache/remote-templates (all ScopeHost).
func (s *scanner) auditCache() {
	const root = "cache"
	rootPath := filepath.Join(s.globalDir, root)
	cDir, ok := s.openAndAudit(s.gDir, root, rootPath, root, 1, ScopeHost)
	if !ok {
		return
	}
	defer func() { _ = cDir.Close() }()

	for _, sub := range []string{"agent-names", "remote-templates"} {
		if subDir, ok := s.openAndAudit(cDir, sub, filepath.Join(rootPath, sub), root, 1, ScopeHost); ok {
			_ = subDir.Close()
		}
	}
}

func isSinglePathElement(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, `/\`) && !strings.ContainsRune(name, 0)
}
