// Copyright 2026 The Scion Authors.

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/util/rootopen"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

// Seams for tests to simulate foreign-owned files without root/chown.
var (
	agentFilesRootOwner  = func(_ string, fi fs.FileInfo) (int, int, bool) { return fileInfoOwner(fi) }
	agentFilesProcessUID = os.Getuid
	agentFilesProcessGID = os.Getgid
)

const (
	maxAgentOwnershipWalkEntries   = 10000
	agentOwnershipWalkReadDirBatch = 128
)

// AgentFilesOwnershipError wraps a filesystem permission error from removing
// an agent directory when a nested entry inside the os.Root is owned by a
// different host UID than the process (ptone/scion#10032). os.Root.RemoveAll
// reports only the top-level leaf name, not the nested foreign-owned path;
// this error preserves the discovered ownership mismatch for server-side
// logging and actionable client errors while still unwrapping to Err.
type AgentFilesOwnershipError struct {
	Path       string
	OwnerPath  string
	OwnerUID   int
	OwnerGID   int
	ProcessUID int
	ProcessGID int
	Err        error
}

func (e *AgentFilesOwnershipError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("agent directory %s contains files owned by uid %d (gid %d), expected uid %d (gid %d)",
		e.OwnerPath, e.OwnerUID, e.OwnerGID, e.ProcessUID, e.ProcessGID)
}

func (e *AgentFilesOwnershipError) Unwrap() error { return e.Err }

// findForeignOwnerInAgentRoot performs a bounded, read-only walk of rel inside
// root without following symlinks, returning the first directory whose owner
// UID differs from the current process's UID. Returns nil when no foreign
// owner is found or the walk limit is reached.
func findForeignOwnerInAgentRoot(root *os.Root, rootDir, rel string) *AgentFilesOwnershipError {
	procUID := agentFilesProcessUID()
	procGID := agentFilesProcessGID()

	queue := []string{filepath.Clean(rel)}
	visited := 0

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		fi, err := root.Lstat(cur)
		if err != nil || !fi.IsDir() {
			continue
		}

		fullCur := filepath.Join(rootDir, cur)
		if uid, gid, ok := agentFilesRootOwner(fullCur, fi); ok && uid != procUID {
			failingPath := fullCur
			if child := firstEntryInAgentRootDir(root, cur); child != "" {
				failingPath = filepath.Join(fullCur, child)
			}
			return &AgentFilesOwnershipError{
				Path:       failingPath,
				OwnerPath:  fullCur,
				OwnerUID:   uid,
				OwnerGID:   gid,
				ProcessUID: procUID,
				ProcessGID: procGID,
			}
		}

		f, err := rootopen.OpenDir(root, cur)
		if err != nil {
			continue
		}
		limitReached := false
		for {
			entries, readErr := f.ReadDir(agentOwnershipWalkReadDirBatch)
			for _, de := range entries {
				visited++
				if visited > maxAgentOwnershipWalkEntries {
					limitReached = true
					break
				}
				if de.Type()&fs.ModeSymlink != 0 {
					continue
				}
				if de.IsDir() {
					queue = append(queue, filepath.Join(cur, de.Name()))
				}
			}
			if limitReached || readErr != nil {
				break
			}
		}
		_ = f.Close()
		if limitReached {
			return nil
		}
	}
	return nil
}

func firstEntryInAgentRootDir(root *os.Root, dir string) string {
	f, err := rootopen.OpenDir(root, dir)
	if err != nil {
		return ""
	}
	entries, err := f.ReadDir(1)
	_ = f.Close()
	if err != nil || len(entries) == 0 {
		return ""
	}
	return entries[0].Name()
}

// resolveDeleteAgentDirs returns the resolved project dir, the agent's
// candidate directories (in-project, legacy, external, hub-state), and the
// agentFilesGuard that governs them, matching deleteAgentFiles.
func resolveDeleteAgentDirs(ctx context.Context, agentName, sharerKey, projectPath, hubProjectID string) (string, []string, *agentFilesGuard, bool) {
	if _, err := checkAgentDirContained(projectPath, agentName, false); err != nil {
		return "", nil, nil, false
	}
	sharerKey, err := validateSharerKey(projectPath, agentName, sharerKey)
	if err != nil {
		return "", nil, nil, false
	}
	resolvedProjectDir, err := config.GetResolvedProjectDir(projectPath)
	if err != nil {
		return "", nil, nil, false
	}
	if _, statErr := os.Stat(resolvedProjectDir); statErr != nil {
		return "", nil, nil, false
	}

	var candidateDirs []string
	var legacyAgentDir string
	if !config.IsSharedProjectConfigDir(resolvedProjectDir) {
		candidateDirs = append(candidateDirs, filepath.Join(resolvedProjectDir, "agents", agentName))
	}
	if legacy := config.LegacySharedProjectAgentDir(resolvedProjectDir, agentName); legacy != "" {
		legacyAgentDir = legacy
		candidateDirs = append(candidateDirs, legacy)
	}

	layout := resolveAgentProjectLayout(resolvedProjectDir)
	var externalAgentDir string
	if layout.externalAgentsRoot != "" {
		externalAgentDir = filepath.Join(layout.externalAgentsRoot, agentName)
		candidateDirs = append(candidateDirs, externalAgentDir)
	}
	hubAgentDir := hubStateDirToRemove(resolvedProjectDir, agentName, hubProjectID, externalAgentDir)
	if hubAgentDir != "" {
		candidateDirs = append(candidateDirs, hubAgentDir)
	}

	keyRoots := []string{hubAgentDir, legacyAgentDir}
	if sharerKey != agentName && layout.sharedBaseIsRepo {
		keyRoots = append(keyRoots, filepath.Join(layout.sharedBase, "worktrees", sharerKey))
	}
	guard := projectAgentFilesGuardWithLayout(ctx, resolvedProjectDir, layout, agentName, keyRoots...)
	return resolvedProjectDir, candidateDirs, guard, true
}

// capturePreDeleteAgentImage reads the agent's image from scion-agent.json
// before the first removal attempt, since a partial RemoveAll may delete
// scion-agent.json before hitting EACCES on home/.
func capturePreDeleteAgentImage(ctx context.Context, agentName, sharerKey, projectPath, hubProjectID string) string {
	_, dirs, _, ok := resolveDeleteAgentDirs(ctx, agentName, sharerKey, projectPath, hubProjectID)
	if !ok {
		return ""
	}
	for _, dir := range dirs {
		data, err := ReadAgentConfigFile(dir)
		if err != nil {
			continue
		}
		var cfg api.ScionConfig
		if err := json.Unmarshal(data, &cfg); err == nil && cfg.Image != "" {
			return cfg.Image
		}
	}
	return ""
}

// resolveDeleteRepairCandidateHomes returns the agent's existing, verified
// home/ directories eligible for ownership repair. Each path must be a real
// directory (never a symlink) and pass guard.check, keeping repair strictly
// confined to the deleted agent's own home directory.
func resolveDeleteRepairCandidateHomes(ctx context.Context, agentName, sharerKey, projectPath, hubProjectID string) ([]string, string) {
	resolvedProjectDir, dirs, guard, ok := resolveDeleteAgentDirs(ctx, agentName, sharerKey, projectPath, hubProjectID)
	if !ok {
		return nil, ""
	}
	seen := make(map[string]struct{}, len(dirs))
	var homes []string
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		// Reject a symlinked agent directory itself before inspecting home/.
		dirInfo, err := os.Lstat(dir)
		if err != nil || dirInfo.Mode()&fs.ModeSymlink != 0 || !dirInfo.IsDir() {
			continue
		}
		homeDir := filepath.Join(dir, "home")
		fi, err := os.Lstat(homeDir)
		if err != nil || fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
			continue
		}
		resolvedHome, err := guard.check(homeDir)
		if err != nil {
			continue
		}
		if _, dup := seen[resolvedHome]; dup {
			continue
		}
		seen[resolvedHome] = struct{}{}
		homes = append(homes, resolvedHome)
	}
	return homes, resolvedProjectDir
}

// resolveDeleteRepairImage finds an already-present local image on rt for the
// ownership repair helper (which runs with --pull=never). It checks the
// agent's recorded image first, then the image of the agent's runtime entry
// that the caller resolved before the entry was removed, then the project's
// effective harness-config images (from settings, then from the
// harness-configs/ directories), each also with the effective image_registry
// and image_tag applied: a Hub with image_registry runs agents on
// <registry>/<image>[:<tag>] while harness configs name the bare image, and
// once the entry is gone (a retried delete) that is the only way to find
// it. It never pulls an image during delete.
func resolveDeleteRepairImage(ctx context.Context, rt runtime.Runtime, resolvedProjectDir, preDeleteImage, runtimeImage string, settings *config.VersionedSettings) string {
	var candidates []string
	seen := map[string]struct{}{}
	add := func(img string) {
		// An image reference never starts with "-"; refuse one that
		// would read as a flag to the runtime CLI.
		if img == "" || strings.HasPrefix(img, "-") {
			return
		}
		if _, ok := seen[img]; ok {
			return
		}
		seen[img] = struct{}{}
		candidates = append(candidates, img)
	}
	add(preDeleteImage)
	add(runtimeImage)
	// The node env (SCION_IMAGE_REGISTRY) beats every settings layer, as on
	// start (run.go). ImageRegistryLayers is nil-safe.
	imageRegistry := config.ResolveImageRegistryLayers(
		settings.ImageRegistryLayers("", config.ImageRegistryFromEnv())).Value
	// The image_tag a start may have applied (ptone/scion#6625): the
	// version default of a release build, or a SCION_IMAGE_TAG or
	// settings-file value. A tag set only in the hub database is not
	// visible here. Whether the hub applied it depends on its experiments,
	// so the tagged form is tried in addition to the untagged one.
	imageTag, err := config.EffectiveImageTag(config.ResolveImageTagLayers(
		settings.ImageTagLayers("", config.ImageTagFromEnv())).Value, version.Version)
	if err != nil {
		imageTag = ""
	}
	addHarness := func(img string) {
		add(img)
		add(config.RewriteImageRegistry(img, imageRegistry))
		if imageTag != "" {
			add(config.RewriteImageTag(img, imageTag))
			add(config.RewriteImageRef(img, imageRegistry, imageTag))
		}
	}
	if settings != nil {
		if settings.DefaultHarnessConfig != "" {
			if hc, ok := settings.HarnessConfigs[settings.DefaultHarnessConfig]; ok {
				addHarness(hc.Image)
			}
		}
		names := make([]string, 0, len(settings.HarnessConfigs))
		for name := range settings.HarnessConfigs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			addHarness(settings.HarnessConfigs[name].Image)
		}
	}
	// Harness configs on disk (ListHarnessConfigDirs: the global and the
	// project's harness-configs/ directories, a project entry replacing a
	// global one of the same name, in name order): a Hub keeps its harness
	// configs there, not in settings. Their images are only checked for
	// local presence.
	if dirs, err := config.ListHarnessConfigDirs(resolvedProjectDir); err == nil {
		for _, hc := range dirs {
			addHarness(hc.Config.Image)
		}
	}
	for _, img := range candidates {
		exists, err := rt.ImageExists(ctx, img)
		if err == nil && exists {
			return img
		}
	}
	return ""
}

// repairAgentHomesForDelete uses the runtime's existing
// AgentHomeOwnershipRepairer to restore ownership of the agent's verified
// home/ directories to the current process's UID:GID after a permission error
// blocked deletion (ptone/scion#10032). It returns true if at least one home
// directory was repaired and the caller should retry removal.
func (m *AgentManager) repairAgentHomesForDelete(ctx context.Context, agentName, sharerKey, projectPath, hubProjectID, preDeleteImage, runtimeImage string) bool {
	if m == nil || m.Runtime == nil {
		return false
	}
	repairer, ok := m.Runtime.(runtime.AgentHomeOwnershipRepairer)
	if !ok {
		return false
	}
	homes, resolvedProjectDir := resolveDeleteRepairCandidateHomes(ctx, agentName, sharerKey, projectPath, hubProjectID)
	if len(homes) == 0 {
		return false
	}
	settings, _, _ := config.LoadEffectiveSettingsFor(ctx, resolvedProjectDir)
	owner := advertisedAgentHomeOwner(settings)
	procUID := agentFilesProcessUID()
	procGID := agentFilesProcessGID()
	if !deleteRepairAllowed(owner, procUID, procGID) {
		slog.Debug("delete: skipping home ownership repair for non-local workspace owner",
			"agent", agentName, "backend", owner.backend, "owner_uid", owner.uid, "owner_gid", owner.gid,
			"process_uid", procUID, "process_gid", procGID)
		return false
	}
	img := resolveDeleteRepairImage(ctx, m.Runtime, resolvedProjectDir, preDeleteImage, runtimeImage, settings)
	if img == "" {
		slog.Warn("delete: agent home ownership repair skipped; no local image available",
			"agent", agentName)
		return false
	}
	repaired := false
	for _, homeDir := range homes {
		slog.Warn("delete: agent directory removal hit permission error; repairing agent home ownership and retrying",
			"agent", agentName, "home", homeDir, "uid", procUID, "gid", procGID, "image", img)
		if err := repairer.RepairAgentHomeOwnership(ctx, runtime.AgentHomeOwnershipRepair{
			HomeDir: homeDir,
			Image:   img,
			UID:     procUID,
			GID:     procGID,
		}); err != nil {
			slog.Warn("delete: agent home ownership repair failed",
				"agent", agentName, "home", homeDir, "error", err)
			continue
		}
		repaired = true
	}
	return repaired
}

// deleteRepairAllowed reports whether a delete may give the agent home back
// to the agent runtime (procUID:procGID) before removing it. The workspace
// owner must be the agent runtime itself; otherwise the helper's chown would
// hand the home to an id the workspace does not use.
//
// On the nfs backend the owner is the export's stable uid and gid, and a
// start-time repair must never change it (agentHomeRepair.run). A delete
// may still repair when that owner is exactly the agent runtime's uid and
// gid: the chown then sets the export's own ids, and the home is removed
// right after. Hubs that run the broker as the export's owner (the usual
// single-VM setup) otherwise keep every agent directory whose home holds a
// file another uid wrote.
func deleteRepairAllowed(owner agentHomeOwner, procUID, procGID int) bool {
	if procUID < 0 || procGID < 0 {
		return false
	}
	if owner.uid != procUID {
		return false
	}
	if owner.backend == "nfs" && owner.gid != procGID {
		return false
	}
	return true
}
