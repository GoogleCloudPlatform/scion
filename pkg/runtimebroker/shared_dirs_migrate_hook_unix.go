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

package runtimebroker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs/migrate"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/shareddirs"
)

// defaultSharedDirsMigrateRetryInterval is the periodic backstop cadence for
// retrying deferred node-local shared-dir migrations while bound containers
// remain running (catches containers that exit outside broker HTTP handlers).
const defaultSharedDirsMigrateRetryInterval = 60 * time.Second

// sharedDirsAuxDiscoveryWait bounds how long the initial startup migration
// pass waits for auxiliary runtime discovery so containers on auxiliary
// runtimes are inspected before migrating any shared dir.
const sharedDirsAuxDiscoveryWait = 30 * time.Second

// Broker part of the project-storage migration's shared-dir step
// (ptone/scion#5823, ptone/scion#5819, ptone/scion#7217). Before the broker
// Layout placed shared dirs on the shared tree, a broker kept a hub-managed
// project's shared dirs node-local at ~/.scion/project-configs/<slug>__<id8>/
// shared-dirs/<name>. Agents on this broker now mount
// <ProjectRoot>/shared-dirs/<name> instead, so on start a broker whose
// Layout resolves shared dirs to the shared tree moves that content there
// with the migration's mover (migrate.Move): copy-only into the leaf the
// authority creates, never overwriting a file, symlinks refused, the source
// kept as <name>.migrated-<ts>. Shared dirs still bound by running containers
// are deferred (OutcomeDeferred) and left untouched in place until those
// containers stop, with event-driven and periodic retries. Each project's
// moves run under its provisioning locks. Projects are matched by the
// hub-written identity of their configuration on the share (project-id and
// project-slug), whose <slug>__<id8> names the legacy directory. Nothing is
// deleted; the emptied legacy trees go with the project's deletion
// (ptone/scion#5835). Per-dir volumes of other runtimes are not touched.

type sharedDirContainerBinds struct {
	agent   migrate.AffectedAgent
	sources []string
}

type sharedDirInspectFailure struct {
	projectID string
	agent     migrate.AffectedAgent
	reason    string
}

type sharedDirBindSnapshot struct {
	listErrs        []string
	containers      []sharedDirContainerBinds
	inspectFailures []sharedDirInspectFailure
}

// inspectableSharedDirRuntimes returns distinct runtimes from s.sweptRuntimes()
// that implement scionrt.MountInspector. Runtimes that do not implement it
// (Kubernetes, Cloud Run) cannot bind broker-host paths.
func (s *Server) inspectableSharedDirRuntimes() []scionrt.Runtime {
	var out []scionrt.Runtime
	seen := map[any]bool{}
	for _, rt := range s.sweptRuntimes() {
		if rt == nil {
			continue
		}
		if _, ok := rt.(scionrt.MountInspector); !ok {
			continue
		}
		if reflect.TypeOf(rt).Comparable() {
			if seen[rt] {
				continue
			}
			seen[rt] = true
		}
		out = append(out, rt)
	}
	return out
}

// inspectSharedDirBinds snapshots the bind mounts of all active Scion
// containers across all inspectable runtimes. Listing or inspection errors are
// recorded so callers fail closed rather than renaming a bound source.
func (s *Server) inspectSharedDirBinds(ctx context.Context) *sharedDirBindSnapshot {
	snap := &sharedDirBindSnapshot{}
	for _, rt := range s.inspectableSharedDirRuntimes() {
		insp := rt.(scionrt.MountInspector)
		listCtx, cancel := context.WithTimeout(ctx, controlPathSweepCallTimeout)
		agents, err := rt.List(listCtx, nil)
		cancel()
		if err != nil {
			snap.listErrs = append(snap.listErrs, fmt.Sprintf("could not list containers on runtime %s: %v", rt.Name(), err))
			continue
		}
		for _, a := range agents {
			if a.ContainerID == "" || a.Phase == "stopped" || a.Labels["scion.name"] == "" {
				continue
			}
			name := a.Name
			if name == "" {
				name = a.Labels["scion.name"]
			}
			affected := migrate.AffectedAgent{
				ID:          a.ID,
				Name:        name,
				ContainerID: a.ContainerID,
				Runtime:     rt.Name(),
			}
			inspectCtx, icancel := context.WithTimeout(ctx, controlPathSweepCallTimeout)
			ib, err := insp.InspectBindMounts(inspectCtx, a.ContainerID)
			icancel()
			if err != nil {
				snap.inspectFailures = append(snap.inspectFailures, sharedDirInspectFailure{
					projectID: a.ProjectID,
					agent:     affected,
					reason:    fmt.Sprintf("could not inspect bind mounts for container %s on runtime %s: %v", shortContainerID(a.ContainerID), rt.Name(), err),
				})
				continue
			}
			var sources []string
			if ib.ReportedKnown {
				for _, b := range ib.Reported {
					if b.Source != "" {
						sources = append(sources, canonicalBindPath(scionrt.NormalizeBindSource(b.Source)))
					}
				}
			}
			recorded, labelErr := scionrt.DecodeBindSourcesLabel(ib.Labels)
			if labelErr == nil {
				for _, b := range recorded {
					if b.Source != "" {
						sources = append(sources, canonicalBindPath(scionrt.NormalizeBindSource(b.Source)))
					}
				}
			} else if !ib.ReportedKnown {
				// Fail closed when the runtime does not report mounts directly
				// (e.g. Apple container) and the LabelBindSources record is
				// missing or unparseable.
				snap.inspectFailures = append(snap.inspectFailures, sharedDirInspectFailure{
					projectID: a.ProjectID,
					agent:     affected,
					reason:    fmt.Sprintf("could not verify bind mounts for container %s on runtime %s: %v", shortContainerID(a.ContainerID), rt.Name(), labelErr),
				})
				continue
			}
			snap.containers = append(snap.containers, sharedDirContainerBinds{
				agent:   affected,
				sources: sources,
			})
		}
	}
	return snap
}

func (snap *sharedDirBindSnapshot) check(s *Server, projectID, srcPath string) ([]migrate.AffectedAgent, string, bool) {
	if snap == nil {
		return nil, "", false
	}
	if len(snap.listErrs) > 0 {
		return nil, strings.Join(snap.listErrs, "; "), true
	}
	if s.locks().projectInUseByOthers(s, projectID) {
		return nil, fmt.Sprintf("project %s has live agents on a sibling broker instance", projectID), true
	}
	srcCanon := canonicalBindPath(srcPath)
	seen := map[migrate.AffectedAgent]bool{}
	var matched []migrate.AffectedAgent
	addAgent := func(a migrate.AffectedAgent) {
		if !seen[a] {
			seen[a] = true
			matched = append(matched, a)
		}
	}
	for _, c := range snap.containers {
		for _, bindSrc := range c.sources {
			if pathsOverlap(bindSrc, srcCanon) {
				addAgent(c.agent)
				break
			}
		}
	}
	var failReasons []string
	for _, f := range snap.inspectFailures {
		if f.projectID == "" || f.projectID == projectID {
			addAgent(f.agent)
			failReasons = append(failReasons, f.reason)
		}
	}
	if len(matched) == 0 && len(failReasons) == 0 {
		return nil, "", false
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].Name != matched[j].Name {
			return matched[i].Name < matched[j].Name
		}
		if matched[i].ID != matched[j].ID {
			return matched[i].ID < matched[j].ID
		}
		if matched[i].ContainerID != matched[j].ContainerID {
			return matched[i].ContainerID < matched[j].ContainerID
		}
		return matched[i].Runtime < matched[j].Runtime
	})
	if len(failReasons) > 0 {
		return matched, strings.Join(failReasons, "; "), true
	}
	return matched, fmt.Sprintf("source is bound by %d running container(s); stop these agents to migrate", len(matched)), true
}

func canonicalBindPath(p string) string {
	cleaned := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	return cleaned
}

// pathsOverlap reports whether two cleaned paths are equal or one contains the
// other on a path-separator boundary (so "scratch" never matches "scratchpad").
func pathsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	sep := string(filepath.Separator)
	if a == sep {
		return strings.HasPrefix(b, sep)
	}
	if b == sep {
		return strings.HasPrefix(a, sep)
	}
	return strings.HasPrefix(a, b+sep) || strings.HasPrefix(b, a+sep)
}

func shortContainerID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// CheckSharedDirInUse reports any running containers on this broker (or
// sibling flat instances) that currently bind sourcePath for projectID.
// A non-nil error indicates fail-closed deferral (e.g. runtime list/inspect
// failure or a sibling flat broker instance with live agents in projectID).
func (s *Server) CheckSharedDirInUse(ctx context.Context, projectID, name, sourcePath string) ([]SharedDirBoundAgent, error) {
	snap := s.inspectSharedDirBinds(ctx)
	affected, reason, deferred := snap.check(s, projectID, sourcePath)
	if !deferred {
		return nil, nil
	}
	out := make([]SharedDirBoundAgent, len(affected))
	for i, a := range affected {
		out[i] = SharedDirBoundAgent{
			ID:          a.ID,
			Name:        a.Name,
			ContainerID: a.ContainerID,
			Runtime:     a.Runtime,
		}
	}
	if len(snap.listErrs) > 0 || len(snap.inspectFailures) > 0 || len(out) == 0 {
		return out, errors.New(reason)
	}
	return out, nil
}

// migrateLocalSharedDirs runs the hook once (see above) and returns the
// mover's results. It does nothing when the broker's shared-dir Layout is
// not shared or its share is not mounted.
func (s *Server) migrateLocalSharedDirs(ctx context.Context) ([]migrate.Result, error) {
	return s.migrateLocalSharedDirsOpts(ctx, migrate.Options{})
}

func (s *Server) migrateLocalSharedDirsOpts(ctx context.Context, opts migrate.Options) ([]migrate.Result, error) {
	layout := s.config.StorageLayout.SharedDirLayout()
	if !layout.Backend.Shared() {
		return nil, nil
	}
	if err := s.ensureLayoutShareMounted(ctx, layout); err != nil {
		return nil, fmt.Errorf("shared-dir share not mounted: %w", err)
	}
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return nil, err
	}
	legacyRoot := filepath.Join(globalDir, projectkeys.ProjectConfigsDir)
	entries, err := os.ReadDir(legacyRoot)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	projects, err := sharedTreeProjects(layout)
	if err != nil {
		return nil, err
	}
	var snap *sharedDirBindSnapshot
	var out []migrate.Result
	for _, e := range entries {
		id, ok := projects[e.Name()]
		if e.Type()&os.ModeSymlink != 0 {
			if ok {
				out = append(out, migrate.Result{
					Step:    migrate.StepSharedDirs,
					Source:  filepath.Join(legacyRoot, e.Name()),
					Outcome: migrate.OutcomeFailed,
					Err:     errors.New("project-configs entry is a symlink; refusing to follow it"),
				})
			}
			continue
		}
		if !e.IsDir() {
			continue
		}
		sdRel := filepath.Join(projectkeys.ProjectConfigsDir, e.Name(), "shared-dirs")
		sdPath := filepath.Join(globalDir, sdRel)
		sdInfo, err := os.Lstat(sdPath)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			if ok {
				out = append(out, migrate.Result{Step: migrate.StepSharedDirs, Source: sdPath, Outcome: migrate.OutcomeFailed, Err: err})
			}
			continue
		}
		if sdInfo.Mode()&os.ModeSymlink != 0 {
			if ok {
				out = append(out, migrate.Result{
					Step:    migrate.StepSharedDirs,
					Source:  sdPath,
					Outcome: migrate.OutcomeFailed,
					Err:     errors.New("shared-dirs is a symlink; refusing to follow it"),
				})
			}
			continue
		}
		if !sdInfo.IsDir() {
			if ok {
				out = append(out, migrate.Result{
					Step:    migrate.StepSharedDirs,
					Source:  sdPath,
					Outcome: migrate.OutcomeFailed,
					Err:     errors.New("shared-dirs is not a directory"),
				})
			}
			continue
		}
		if !ok {
			// Not a project on this share, its identity is not seeded yet,
			// or its slug changed: say so when it holds shared dirs, which
			// then stay node-local until a later start matches them.
			if names, err := os.ReadDir(sdPath); err == nil && len(names) > 0 {
				slog.Info("Node-local shared dirs not migrated: no project on the shared tree matches this project-configs entry",
					"entry", e.Name())
			}
			continue
		}
		names, err := os.ReadDir(sdPath)
		if err != nil {
			out = append(out, migrate.Result{Step: migrate.StepSharedDirs, Source: sdPath, Outcome: migrate.OutcomeFailed, Err: err})
			continue
		}
		var pending []string
		for _, n := range names {
			if (n.IsDir() || n.Type()&os.ModeSymlink != 0) && !strings.Contains(n.Name(), migrate.MigratedSuffix) {
				pending = append(pending, n.Name())
			}
		}
		if len(pending) == 0 {
			continue
		}
		if snap == nil {
			snap = s.inspectSharedDirBinds(ctx)
		}
		res, err := s.moveProjectSharedDirs(ctx, layout, id, migrate.Tree{Base: globalDir, Rel: sdRel}, pending, opts, snap)
		if err != nil {
			out = append(out, migrate.Result{Step: migrate.StepSharedDirs, Source: sdPath, Outcome: migrate.OutcomeFailed, Err: err})
			continue
		}
		out = append(out, res...)
	}
	return out, nil
}

// sharedTreeProjects maps the legacy directory name <slug>__<id8> of every
// project on layout's tree whose configuration carries the hub-written
// project-id and project-slug (config.IsSharedProjectConfigDir) to its ID.
func sharedTreeProjects(layout projectfs.Layout) (map[string]string, error) {
	probe, err := layout.ProjectRoot("00000000-0000-0000-0000-000000000000")
	if err != nil {
		return nil, err
	}
	tree := filepath.Dir(probe.HostPath)
	entries, err := os.ReadDir(tree)
	if os.IsNotExist(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		scionDir := filepath.Join(tree, e.Name(), config.DotScion)
		if !config.IsSharedProjectConfigDir(scionDir) {
			continue
		}
		slug, err := config.ReadProjectSlug(scionDir)
		if err != nil {
			continue
		}
		out[projectfs.LocalConfigDirName(slug, e.Name())] = e.Name()
	}
	return out, nil
}

// moveProjectSharedDirs moves (or, with opts.DryRun, plans moving) the named
// node-local shared dirs under src into project projectID's shared-dir leaves
// on layout. Real moves run under the project's provisioning locks and re-check
// running container bind mounts under the lock; a dry run neither creates the
// provisioning state dir nor locks.
func (s *Server) moveProjectSharedDirs(ctx context.Context, layout projectfs.Layout, projectID string, src migrate.Tree, names []string, opts migrate.Options, snap *sharedDirBindSnapshot) ([]migrate.Result, error) {
	ws, err := layout.Resolve(projectfs.Project{ID: projectID}, "", projectfs.WorkspaceMount(projectfs.ModeSharedPlain, ""))
	if err != nil {
		return nil, err
	}
	base, err := filepath.EvalSymlinks(layout.HostBase)
	if err != nil {
		return nil, fmt.Errorf("resolve host base: %w", err)
	}
	// Owners as the hub's migration normalises them: the Layout's uid/gid
	// when it names one (an unset id is left unchanged).
	var owner *migrate.Ownership
	if layout.UID > 0 || layout.GID > 0 {
		owner = &migrate.Ownership{UID: -1, GID: -1}
		if layout.UID > 0 {
			owner.UID = layout.UID
		}
		if layout.GID > 0 {
			owner.GID = layout.GID
		}
	}
	var out []migrate.Result
	var toMove []string
	resolvedTargets := make(map[string]projectfs.Resolved, len(names))
	for _, name := range names {
		from := migrate.Tree{Base: src.Base, Rel: filepath.Join(src.Rel, name)}
		r, err := layout.Resolve(projectfs.Project{ID: projectID}, "", projectfs.SharedDirMount(api.SharedDir{Name: name}, ""))
		if err != nil {
			out = append(out, migrate.Result{Step: migrate.StepSharedDirs, Source: from.String(), Outcome: migrate.OutcomeFailed, Err: fmt.Errorf("resolve target: %w", err)})
			continue
		}
		if affected, reason, deferred := snap.check(s, projectID, from.String()); deferred {
			out = append(out, migrate.Result{
				Step:           migrate.StepSharedDirs,
				Source:         from.String(),
				Target:         migrate.Tree{Base: r.HostBase, Rel: r.RelPath}.String(),
				Outcome:        migrate.OutcomeDeferred,
				DeferredReason: reason,
				AffectedAgents: affected,
			})
			continue
		}
		resolvedTargets[name] = r
		toMove = append(toMove, name)
	}
	if len(toMove) == 0 {
		return out, nil
	}
	moveSelected := func(runCtx context.Context, lockSnap *sharedDirBindSnapshot) {
		moveOpts := opts
		moveOpts.Context = runCtx
		moveOpts.Owner = owner
		for _, name := range toMove {
			from := migrate.Tree{Base: src.Base, Rel: filepath.Join(src.Rel, name)}
			target := resolvedTargets[name]
			targetTree := migrate.Tree{Base: target.HostBase, Rel: target.RelPath}
			if lockSnap != nil {
				if affected, reason, deferred := lockSnap.check(s, projectID, from.String()); deferred {
					out = append(out, migrate.Result{
						Step:           migrate.StepSharedDirs,
						Source:         from.String(),
						Target:         targetTree.String(),
						Outcome:        migrate.OutcomeDeferred,
						DeferredReason: reason,
						AffectedAgents: affected,
					})
					continue
				}
			}
			out = append(out, migrate.Move(migrate.Spec{
				Step:      migrate.StepSharedDirs,
				Source:    from,
				Target:    targetTree,
				NoRename:  true,
				Normalize: migrate.NormalizeSharedDir,
				PrepareTarget: func() error {
					root, err := target.Open(true)
					if err != nil {
						return err
					}
					return root.Close()
				},
			}, moveOpts))
		}
	}
	if opts.DryRun {
		moveSelected(ctx, nil)
		return out, nil
	}
	stateRel := filepath.Join(filepath.Dir(ws.RelPath), provision.ProvisionStateDirName)
	fd, _, err := projectfs.EnsureSharedLeaf(base, stateRel)
	if err != nil {
		return nil, fmt.Errorf("create provisioning state dir: %w", err)
	}
	if err := shareddirs.CloseFd(fd); err != nil {
		return nil, err
	}
	err = provision.WithWorkspaceProvisionLocks(ctx, filepath.Join(base, ws.RelPath), func(lockCtx context.Context) error {
		// Re-check container bind mounts under the provisioning lock to close
		// any TOCTOU window between the initial pass snapshot and Move.
		lockSnap := s.inspectSharedDirBinds(lockCtx)
		moveSelected(lockCtx, lockSnap)
		return nil
	})
	return out, err
}

// startSharedDirsMigrationHook runs migrateLocalSharedDirs in a background
// cancellable loop. If the initial pass completes with zero deferred items and
// zero errors, the loop exits cleanly. Otherwise it retries on container
// stop/delete triggers (triggerSharedDirsMigrationRetry) and a periodic
// backstop ticker until all deferred shared dirs converge or Shutdown cancels
// the loop.
func (s *Server) startSharedDirsMigrationHook(ctx context.Context) {
	if !s.config.StorageLayout.SharedDirLayout().Backend.Shared() {
		return
	}
	s.sharedDirsMigrateOnce.Do(func() {
		loopCtx, cancel := context.WithCancel(ctx)
		notify := make(chan struct{}, 1)
		done := make(chan struct{})
		s.mu.Lock()
		s.sharedDirsMigrateCancel = cancel
		s.sharedDirsMigrateNotify = notify
		s.sharedDirsMigrateDone = done
		interval := s.sharedDirsMigrateInterval
		s.mu.Unlock()
		if interval <= 0 {
			interval = defaultSharedDirsMigrateRetryInterval
		}
		go func() {
			defer close(done)
			defer cancel()

			// Wait briefly for auxiliary runtime discovery (no-op on flat
			// brokers or when discovery was not started) so containers on
			// auxiliary runtimes are inspected before the first pass.
			s.waitAuxiliaryRuntimeDiscoveryCtx(loopCtx, sharedDirsAuxDiscoveryWait)
			if loopCtx.Err() != nil {
				return
			}

			runPass := func() bool {
				res, err := s.migrateLocalSharedDirs(loopCtx)
				if err != nil {
					if loopCtx.Err() != nil {
						return false
					}
					slog.Warn("Node-local shared dirs were not migrated to the shared tree; retrying", "error", err)
					return true
				}
				logSharedDirsMigrationResults(slog.Default(), res)
				return hasDeferredSharedDirResult(res)
			}

			if !runPass() {
				return
			}

			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-loopCtx.Done():
					return
				case <-notify:
				case <-ticker.C:
				}
				if loopCtx.Err() != nil {
					return
				}
				if !runPass() {
					return
				}
			}
		}()
	})
}

func hasDeferredSharedDirResult(res []migrate.Result) bool {
	for _, r := range res {
		if r.Outcome == migrate.OutcomeDeferred {
			return true
		}
	}
	return false
}

// stopSharedDirsMigrationHook cancels the background shared-dir migration
// retry loop if running.
func (s *Server) stopSharedDirsMigrationHook() {
	s.mu.RLock()
	cancel := s.sharedDirsMigrateCancel
	s.mu.RUnlock()
	if cancel != nil {
		cancel()
	}
}

// triggerSharedDirsMigrationRetry wakes the background shared-dir migration
// retry loop (if still running with deferred items) after a container stops or
// is deleted. It is a non-blocking no-op once converged or not started.
func (s *Server) triggerSharedDirsMigrationRetry() {
	s.mu.RLock()
	ch := s.sharedDirsMigrateNotify
	done := s.sharedDirsMigrateDone
	s.mu.RUnlock()
	if ch == nil {
		return
	}
	if done != nil {
		select {
		case <-done:
			return
		default:
		}
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func formatAffectedAgentForLog(a migrate.AffectedAgent) string {
	label := a.Name
	if label == "" {
		label = a.ID
	}
	if label == "" {
		label = shortContainerID(a.ContainerID)
	}
	var parts []string
	if a.ID != "" {
		parts = append(parts, "id="+a.ID)
	}
	if a.ContainerID != "" {
		parts = append(parts, "container="+shortContainerID(a.ContainerID))
	}
	if a.Runtime != "" {
		parts = append(parts, "runtime="+a.Runtime)
	}
	if len(parts) == 0 {
		return label
	}
	return fmt.Sprintf("%s (%s)", label, strings.Join(parts, ", "))
}

func logSharedDirsMigrationResults(logger *slog.Logger, res []migrate.Result) {
	for _, r := range res {
		attrs := []any{"step", r.Step, "outcome", r.Outcome, "source", r.Source, "target", r.Target,
			"copied", r.Copied, "identical", r.Identical, "conflicts", len(r.Conflicts), "refused", len(r.Refused)}
		if r.Backup != "" {
			attrs = append(attrs, "backup", r.Backup)
		}
		if len(r.Conflicts) > 0 {
			attrs = append(attrs, "conflict_entries", r.Conflicts)
		}
		if len(r.Refused) > 0 {
			attrs = append(attrs, "refused_entries", r.Refused)
		}
		if r.Err != nil {
			logger.Warn("Node-local shared dir migration failed", append(attrs, "error", r.Err)...)
			continue
		}
		if r.Outcome == migrate.OutcomeDeferred {
			if r.DeferredReason != "" {
				attrs = append(attrs, "reason", r.DeferredReason)
			}
			if len(r.AffectedAgents) > 0 {
				formatted := make([]string, 0, len(r.AffectedAgents))
				for _, a := range r.AffectedAgents {
					formatted = append(formatted, formatAffectedAgentForLog(a))
				}
				attrs = append(attrs, "affected_agents", formatted)
			}
			logger.Warn("Node-local shared dir migration deferred while running container(s) bind source", attrs...)
			continue
		}
		if r.Moved() || len(r.Refused) > 0 || len(r.Conflicts) > 0 {
			logger.Info("Node-local shared dir migrated to the shared tree", attrs...)
		}
		for _, rf := range r.Refused {
			warnAttrs := []any{"source", r.Source, "target", r.Target, "entry", rf}
			if r.Backup != "" {
				warnAttrs = append(warnAttrs, "backup", r.Backup)
			}
			logger.Warn("Node-local shared dir migration skipped refused entry (not copied)", warnAttrs...)
		}
	}
}
