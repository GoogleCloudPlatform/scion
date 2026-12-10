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

package hub

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/shareddirs"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// clonedProjectIdentityTimeout bounds the hub-start pass that aligns the
// workspace identity of hub-cloned projects with their hub project IDs.
const clonedProjectIdentityTimeout = 5 * time.Minute

// alignOutcome is the result of aligning one workspace identity.
type alignOutcome string

const (
	// alignAlreadyMatching: the workspace identity already is the hub
	// project ID. Nothing was changed.
	alignAlreadyMatching alignOutcome = "already_matching"
	// alignNoIdentity: the workspace has no .scion entry. Nothing was
	// changed.
	alignNoIdentity alignOutcome = "no_identity"
	// alignAligned: the hub project ID was recorded as the workspace
	// identity (after moving the project config directory when there was
	// one to move).
	alignAligned alignOutcome = "aligned"
	// alignSkippedInUse: an agent of the project may be using its project
	// config directory. Nothing was changed.
	alignSkippedInUse alignOutcome = "skipped_in_use"
	// alignSkippedTargetExists: both the current project config directory
	// and the one named after the hub project ID hold files. Nothing was
	// changed; the two need to be reconciled by hand.
	alignSkippedTargetExists alignOutcome = "skipped_target_exists"
	// alignSkippedUnexpectedIdentity: the recorded identity does not name
	// a directory directly under the project-configs directory in the
	// <slug>__<id8> form. Nothing was changed.
	alignSkippedUnexpectedIdentity alignOutcome = "skipped_unexpected_identity"
	// alignSkippedNotFormerID: the recorded identity is neither the
	// project's own ID nor a former ID of it (see recordedProjectRelation).
	// Nothing was changed.
	alignSkippedNotFormerID alignOutcome = "skipped_not_former_id"
	// alignSkippedOtherProjectDir: the recorded identity is the project's
	// own ID under another slug, but the project config directory it names
	// belongs to another live project (a <slug>__<id8> prefix collision).
	// Nothing was changed.
	alignSkippedOtherProjectDir alignOutcome = "skipped_other_project_dir"
)

// identityAlignment describes what alignWorkspaceProjectIdentity did.
type identityAlignment struct {
	Outcome alignOutcome
	// Relocated is true when the project config directory was moved to
	// the name derived from the hub project ID.
	Relocated bool
	// RecordedID is the project ID the workspace recorded. It is set for
	// alignSkippedNotFormerID and alignSkippedOtherProjectDir.
	RecordedID string
}

// Changed reports whether the workspace identity was rewritten.
func (a identityAlignment) Changed() bool { return a.Outcome == alignAligned }

// alignError is a failure of alignWorkspaceProjectIdentity at a named step.
type alignError struct {
	step string
	err  error
}

func (e *alignError) Error() string { return e.step + ": " + e.err.Error() }
func (e *alignError) Unwrap() error { return e.err }

func alignFailed(step string, err error) error { return &alignError{step: step, err: err} }

// confinedProjectConfigRoot returns ~/.scion/project-configs/<slug>__<id8>
// for slug and projectID. ok is false unless projectID is a valid project
// ID and config.ConfinedProjectConfigRoot accepts slug and projectID (its
// path-element rule includes validateProjectSlug's).
func confinedProjectConfigRoot(slug, projectID string) (root string, ok bool) {
	if !shareddirs.ValidProjectID(projectID) {
		return "", false
	}
	return config.ConfinedProjectConfigRoot(slug, projectID)
}

// alignWorkspaceProjectIdentity makes projectID (the hub project ID) the
// identity of the hub-cloned workspace at workspacePath, so that its project
// config directory is named <slug>__<first 8 chars of projectID>.
//
// Both the recorded identity and the hub record must name a directory
// directly under ~/.scion/project-configs in the <slug>__<id8> form;
// otherwise nothing is changed (alignSkippedUnexpectedIdentity).
//
// Only an identity of the same project is aligned. relation is called with
// the recorded slug and ID before any filesystem inspection; unless it
// reports recordedSameProject, nothing is changed (alignSkippedNotFormerID
// or alignSkippedOtherProjectDir).
//
// When the workspace holds a different identity, its project config
// directory is first moved to the hub-derived name, then the identity is
// rewritten. A hub-derived directory made up only of empty directories is
// replaced. If both directories hold files, nothing is changed
// (alignSkippedTargetExists). Moving before rewriting keeps the operation
// repeatable: a run interrupted between the two steps finishes on the next
// run. Once the identity matches, the call is a no-op.
//
// inUse is called after all checks and immediately before the first change;
// when it reports true, nothing is changed (alignSkippedInUse).
func alignWorkspaceProjectIdentity(workspacePath, slug, projectID string, relation func(recordedSlug, recordedID string) (recordedRelation, error), inUse func() (bool, error)) (identityAlignment, error) {
	current, err := config.ReadWorkspaceIdentity(workspacePath)
	if err != nil {
		// A recorded project ID outside the project ID format is an identity
		// outside the expected form.
		if errors.Is(err, config.ErrInvalidProjectID) {
			return identityAlignment{Outcome: alignSkippedUnexpectedIdentity}, nil
		}
		return identityAlignment{}, alignFailed("read workspace identity", err)
	}
	if current == nil {
		return identityAlignment{Outcome: alignNoIdentity}, nil
	}
	if current.Matches(slug, projectID) {
		return identityAlignment{Outcome: alignAlreadyMatching}, nil
	}

	target, ok := confinedProjectConfigRoot(slug, projectID)
	if !ok {
		return identityAlignment{Outcome: alignSkippedUnexpectedIdentity}, nil
	}
	var previous string
	if current.ID != "" {
		if previous, ok = confinedProjectConfigRoot(current.Slug, current.ID); !ok {
			return identityAlignment{Outcome: alignSkippedUnexpectedIdentity}, nil
		}
		rel, err := relation(current.Slug, current.ID)
		if err != nil {
			return identityAlignment{}, alignFailed("look up recorded project", err)
		}
		switch rel {
		case recordedSameProject:
		case recordedOtherProjectDir:
			return identityAlignment{Outcome: alignSkippedOtherProjectDir, RecordedID: current.ID}, nil
		default:
			return identityAlignment{Outcome: alignSkippedNotFormerID, RecordedID: current.ID}, nil
		}
	}

	move, err := planConfigRootMove(previous, target)
	if err != nil {
		return identityAlignment{}, alignFailed("inspect project config directories", err)
	}
	if move == moveBlocked {
		return identityAlignment{Outcome: alignSkippedTargetExists}, nil
	}

	busy, err := inUse()
	if err != nil {
		return identityAlignment{}, alignFailed("list project agents", err)
	}
	if busy {
		return identityAlignment{Outcome: alignSkippedInUse}, nil
	}

	res := identityAlignment{Outcome: alignAligned}
	if move == moveReplaceEmpty {
		if err := removeEmptyDirs(target); err != nil {
			if errors.Is(err, errConfigRootNotEmpty) {
				return identityAlignment{Outcome: alignSkippedTargetExists}, nil
			}
			return identityAlignment{}, alignFailed("clear empty project config directory", err)
		}
	}
	if move == moveRename || move == moveReplaceEmpty {
		if err := os.Rename(previous, target); err != nil {
			return identityAlignment{}, alignFailed("move project config directory", err)
		}
		res.Relocated = true
	}
	if err := current.Write(slug, projectID); err != nil {
		return identityAlignment{Outcome: alignAligned, Relocated: res.Relocated}, alignFailed("write workspace identity", err)
	}
	return res, nil
}

// configRootMove is the planned handling of the project config directory.
type configRootMove int

const (
	// moveNone: there is no previous directory to move (none recorded,
	// absent, or the same directory as the target).
	moveNone configRootMove = iota
	// moveRename: the previous directory is moved to the absent target.
	moveRename
	// moveReplaceEmpty: the target holds only empty directories; they are
	// removed and the previous directory is moved in their place.
	moveReplaceEmpty
	// moveBlocked: the target holds files; nothing is moved.
	moveBlocked
)

// planConfigRootMove decides how the project config directory previous is
// brought to target. It only inspects the filesystem.
func planConfigRootMove(previous, target string) (configRootMove, error) {
	if previous == "" || previous == target {
		return moveNone, nil
	}
	if _, err := os.Lstat(previous); err != nil {
		if os.IsNotExist(err) {
			return moveNone, nil
		}
		return moveNone, err
	}
	info, err := os.Lstat(target)
	if err != nil {
		if os.IsNotExist(err) {
			return moveRename, nil
		}
		return moveNone, err
	}
	if !info.IsDir() {
		return moveBlocked, nil
	}
	empty, err := onlyEmptyDirs(target)
	if err != nil {
		return moveNone, err
	}
	if !empty {
		return moveBlocked, nil
	}
	return moveReplaceEmpty, nil
}

// onlyEmptyDirs reports whether root is a directory tree containing nothing
// but directories.
func onlyEmptyDirs(root string) (bool, error) {
	empty := true
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			empty = false
			return filepath.SkipAll
		}
		return nil
	})
	return empty, err
}

// errConfigRootNotEmpty reports that a project config directory expected to
// hold only empty directories holds an entry that is not one.
var errConfigRootNotEmpty = errors.New("project config directory is not empty")

// removeEmptyDirs removes the empty directories of the tree at root, deepest
// first. Only directories are ever removed: entries of any other type are
// left in place, and a directory that is not empty (for example because an
// entry appeared after the tree was inspected) stops the removal with
// errConfigRootNotEmpty.
func removeEmptyDirs(root string) error {
	var dirs []string
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	}); err != nil {
		return err
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	for _, dir := range dirs {
		if err := os.Remove(dir); err != nil {
			if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
				return errConfigRootNotEmpty
			}
			return err
		}
	}
	return nil
}

// projectConfigInUse reports whether an agent of the project may be using
// its project config directory: any non-deleted agent whose phase is not
// stopped or error.
func (s *Server) projectConfigInUse(ctx context.Context, projectID string) (bool, error) {
	cursor := ""
	for {
		result, err := s.store.ListAgents(ctx, store.AgentFilter{ProjectID: projectID}, store.ListOptions{
			Limit:          200,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return false, err
		}
		for _, a := range result.Items {
			switch state.Phase(a.Phase) {
			case state.PhaseStopped, state.PhaseError, state.PhaseHalted:
			default:
				return true, nil
			}
		}
		if result.NextCursor == "" {
			return false, nil
		}
		cursor = result.NextCursor
	}
}

// recordedRelation is how a recorded workspace identity relates to the
// project being aligned.
type recordedRelation int

const (
	// recordedNotFormer: the identity is not one of the project's.
	recordedNotFormer recordedRelation = iota
	// recordedSameProject: the identity is the project's own ID under
	// another slug, or a former ID of the project.
	recordedSameProject
	// recordedOtherProjectDir: the identity is the project's own ID under
	// another slug, and another live project owns the project config
	// directory it names.
	recordedOtherProjectDir
)

// recordedProjectRelation classifies the recorded identity
// recordedSlug/recordedID against project. The hub keeps no history of
// project IDs, so:
//   - the project's own ID under another slug (left by a slug rename) is the
//     same project, unless another live project owns its project config
//     directory <recordedSlug>__<id8>. Directory names derive from (slug,
//     id8) and slugs are unique, so at most one live project maps to that
//     directory: the one holding recordedSlug, when its ID shares the
//     project's id8;
//   - any other ID is a former ID of the project when it lies in the
//     project's own config namespace (recordedSlug is the project's slug)
//     and is the ID of no live project.
//
// A store error other than not found is returned, and nothing is changed.
func (s *Server) recordedProjectRelation(ctx context.Context, project *store.Project, recordedSlug, recordedID string) (recordedRelation, error) {
	if recordedID == project.ID {
		return s.ownIDRelation(ctx, project, recordedSlug)
	}
	if recordedSlug != project.Slug {
		return recordedNotFormer, nil
	}
	_, err := s.store.GetProject(ctx, recordedID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return recordedSameProject, nil
	case err != nil:
		return recordedNotFormer, err
	}
	return recordedNotFormer, nil
}

// errNoProjectFromLookup reports a project lookup that returned neither a
// project nor an error.
var errNoProjectFromLookup = errors.New("project lookup returned no project and no error")

// ownIDRelation classifies the project's own ID recorded under
// recordedSlug: recordedOtherProjectDir when the live project holding
// recordedSlug is another project whose project config directory is the
// one <recordedSlug>__<id8 of project.ID> names, else recordedSameProject.
// A slug lookup that returns no project and no error is a failure
// (errNoProjectFromLookup), so nothing is changed.
func (s *Server) ownIDRelation(ctx context.Context, project *store.Project, recordedSlug string) (recordedRelation, error) {
	if recordedSlug == project.Slug {
		return recordedSameProject, nil
	}
	holder, err := s.store.GetProjectBySlug(ctx, recordedSlug)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return recordedSameProject, nil
	case err != nil:
		return recordedNotFormer, err
	case holder == nil:
		return recordedNotFormer, errNoProjectFromLookup
	}
	if holder.ID == project.ID {
		return recordedSameProject, nil
	}
	recordedRoot, ok := confinedProjectConfigRoot(recordedSlug, project.ID)
	if !ok {
		return recordedNotFormer, nil
	}
	if holderRoot, ok := confinedProjectConfigRoot(holder.Slug, holder.ID); ok && holderRoot == recordedRoot {
		return recordedOtherProjectDir, nil
	}
	return recordedSameProject, nil
}

// alignErrorAttrs returns log attributes for an alignment failure that carry
// no filesystem paths: the failed step, and for filesystem errors the
// operation and the underlying error only.
func alignErrorAttrs(err error) []any {
	attrs := []any{}
	var ae *alignError
	if errors.As(err, &ae) {
		attrs = append(attrs, "step", ae.step)
	}
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	switch {
	case errors.As(err, &pathErr):
		attrs = append(attrs, "op", pathErr.Op, "error", fmt.Sprint(pathErr.Err))
	case errors.As(err, &linkErr):
		attrs = append(attrs, "op", linkErr.Op, "error", fmt.Sprint(linkErr.Err))
	}
	return attrs
}

// identityAlignmentCounts summarizes one alignClonedProjectIdentities pass.
type identityAlignmentCounts struct {
	aligned, alreadyMatching, noIdentity, skippedInUse, skippedTargetExists,
	skippedUnexpectedIdentity, skippedNotFormerID, skippedOtherProjectDir, failed, notReached int
}

func (c *identityAlignmentCounts) add(outcome alignOutcome) {
	switch outcome {
	case alignAligned:
		c.aligned++
	case alignAlreadyMatching:
		c.alreadyMatching++
	case alignNoIdentity:
		c.noIdentity++
	case alignSkippedInUse:
		c.skippedInUse++
	case alignSkippedTargetExists:
		c.skippedTargetExists++
	case alignSkippedUnexpectedIdentity:
		c.skippedUnexpectedIdentity++
	case alignSkippedNotFormerID:
		c.skippedNotFormerID++
	case alignSkippedOtherProjectDir:
		c.skippedOtherProjectDir++
	}
}

func (c identityAlignmentCounts) attrs() []any {
	return []any{
		"aligned", c.aligned,
		"already_matching", c.alreadyMatching,
		"no_identity", c.noIdentity,
		"skipped_in_use", c.skippedInUse,
		"skipped_target_exists", c.skippedTargetExists,
		"skipped_unexpected_identity", c.skippedUnexpectedIdentity,
		"skipped_not_former_id", c.skippedNotFormerID,
		"skipped_other_project_dir", c.skippedOtherProjectDir,
		"failed", c.failed,
		"not_reached", c.notReached,
	}
}

// startClonedProjectIdentityAlignment runs alignClonedProjectIdentities in
// the background at hub start.
func (s *Server) startClonedProjectIdentityAlignment(ctx context.Context) {
	s.startupStorageWork.goTracked(ctx, func(runCtx context.Context) {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("cloned project identity: recovered from panic", "panic_type", fmt.Sprintf("%T", r))
			}
		}()
		runCtx, cancel := context.WithTimeout(runCtx, clonedProjectIdentityTimeout)
		defer cancel()
		s.alignClonedProjectIdentities(runCtx)
	})
}

// alignClonedProjectIdentities makes the hub project ID the workspace
// identity of every hub-cloned (shared-workspace git) project on this hub,
// and logs one summary line of counts. It runs only on the local workspace
// backend: on a shared backend the project's identity lives in its project
// configuration at the project root, and a .scion entry in
// the workspace is repository content that never supplies identity. Each project that is skipped or
// fails is logged by project ID; a skipped or failed project is handled
// again on the next hub start.
func (s *Server) alignClonedProjectIdentities(ctx context.Context) identityAlignmentCounts {
	logger := s.projectsLogger()
	var counts identityAlignmentCounts
	if s.workspaceBackendShared() {
		return counts
	}
	cursor := ""
	total, seen := 0, 0
	for {
		result, err := s.store.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{
			Limit:  500,
			Cursor: cursor,
		})
		if err != nil {
			if ctx.Err() != nil {
				counts.notReached = total - seen
				logger.Warn("cloned project identity: pass stopped before all projects were reached", counts.attrs()...)
				return counts
			}
			logger.Warn("cloned project identity: failed to list projects", "error", err.Error())
			counts.failed++
			logger.Info("cloned project identity: pass finished", counts.attrs()...)
			return counts
		}
		if cursor == "" {
			total = result.TotalCount
		}
		for i := range result.Items {
			if ctx.Err() != nil {
				counts.notReached = max(total-seen, len(result.Items)-i)
				logger.Warn("cloned project identity: pass stopped before all projects were reached", counts.attrs()...)
				return counts
			}
			seen++
			project := &result.Items[i]
			if !project.IsSharedWorkspace() {
				continue
			}
			outcome, ok := s.alignClonedProjectIdentity(ctx, project)
			if !ok {
				counts.failed++
				continue
			}
			counts.add(outcome)
		}
		if result.NextCursor == "" {
			break
		}
		cursor = result.NextCursor
	}
	logger.Info("cloned project identity: pass finished", counts.attrs()...)
	return counts
}

// alignClonedProjectIdentity aligns one hub-cloned project and logs any skip
// or failure by project ID. ok is false when the project failed.
func (s *Server) alignClonedProjectIdentity(ctx context.Context, project *store.Project) (alignOutcome, bool) {
	logger := s.projectsLogger()

	resolved, err := s.projectWorkspaceResolved(project)
	if err != nil {
		logger.Warn("cloned project identity: no workspace location for project", "project_id", project.ID)
		return "", false
	}
	workspacePath := resolved.HostPath

	relation := func(recordedSlug, recordedID string) (recordedRelation, error) {
		return s.recordedProjectRelation(ctx, project, recordedSlug, recordedID)
	}
	res, err := alignWorkspaceProjectIdentity(workspacePath, project.Slug, project.ID, relation, func() (bool, error) {
		return s.projectConfigInUse(ctx, project.ID)
	})
	if err != nil {
		attrs := append([]any{"project_id", project.ID, "relocated", res.Relocated}, alignErrorAttrs(err)...)
		logger.Warn("cloned project identity: failed to align workspace identity", attrs...)
		return "", false
	}

	switch res.Outcome {
	case alignAligned:
		logger.Info("cloned project identity: workspace identity set to hub project ID",
			"project_id", project.ID, "relocated", res.Relocated)
	case alignNoIdentity:
		logger.Info("cloned project identity: workspace has no project identity, skipped", "project_id", project.ID)
	case alignSkippedInUse:
		logger.Info("cloned project identity: project has agents in use, skipped until a later hub start",
			"project_id", project.ID)
	case alignSkippedTargetExists:
		logger.Warn("cloned project identity: project config directory for the hub project ID already holds files, skipped",
			"project_id", project.ID)
	case alignSkippedUnexpectedIdentity:
		logger.Warn("cloned project identity: recorded workspace identity is not in the expected form, skipped",
			"project_id", project.ID)
	case alignSkippedNotFormerID:
		logger.Warn("cloned project identity: recorded workspace identity is not a former ID of the project, skipped",
			"project_id", project.ID, "recorded_project_id", res.RecordedID)
	case alignSkippedOtherProjectDir:
		logger.Warn("cloned project identity: project config directory of the recorded identity belongs to another project, skipped",
			"project_id", project.ID, "recorded_project_id", res.RecordedID)
	}
	return res.Outcome, true
}
