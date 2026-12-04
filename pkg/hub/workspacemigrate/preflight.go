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

package workspacemigrate

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ValidateRequest normalizes defaults and validates static request fields.
// Returns an error wrapping ErrInvalidRequest on invalid input (mapped to 400).
func ValidateRequest(req *Request) error {
	if req == nil {
		return fmt.Errorf("%w: request body is required", ErrInvalidRequest)
	}
	req.TargetMode = strings.TrimSpace(req.TargetMode)
	req.GitRemote = strings.TrimSpace(req.GitRemote)
	req.DefaultBranch = strings.TrimSpace(req.DefaultBranch)
	req.PreserveAs = strings.TrimSpace(req.PreserveAs)
	req.Reincarnate = strings.TrimSpace(req.Reincarnate)

	if req.TargetMode != string(store.SharingModeClonePerAgent) {
		return fmt.Errorf("%w: targetMode must be %q", ErrInvalidRequest, store.SharingModeClonePerAgent)
	}
	if req.DefaultBranch == "" {
		req.DefaultBranch = DefaultBranch
	}
	if req.PreserveAs == "" {
		req.PreserveAs = DefaultPreserveAs
	}
	if err := api.ValidateSharedDirs([]api.SharedDir{{Name: req.PreserveAs}}); err != nil {
		return fmt.Errorf("%w: preserveAs: %v", ErrInvalidRequest, err)
	}
	if req.Reincarnate == "" {
		req.Reincarnate = DefaultReincarnate
	}
	// Slice 1 accepts reincarnate absent or "none"; slice 4 adds "running" and "all".
	if req.Reincarnate != DefaultReincarnate {
		return fmt.Errorf("%w: reincarnate must be %q (batch reincarnation is not yet supported)", ErrInvalidRequest, DefaultReincarnate)
	}
	return nil
}

// IsTransitioningPhase reports whether an agent phase indicates an active
// lifecycle transition that blocks workspace migration (§4).
func IsTransitioningPhase(phase string) bool {
	switch state.Phase(phase) {
	case state.PhaseProvisioning, state.PhaseCloning, state.PhaseStarting, state.PhaseStopping:
		return true
	default:
		return false
	}
}

// IsRunningPhase reports whether an agent is currently running.
func IsRunningPhase(phase string) bool {
	return state.Phase(phase) == state.PhaseRunning
}

func (r *PreflightResult) add(c PreflightCheck) {
	r.Checks = append(r.Checks, c)
	if c.Status == CheckStatusBlock && !r.Blocked {
		r.Blocked = true
		r.BlockCode = c.Check
	}
}

// Preflight evaluates all Slice 1 preflight checks without mutating state.
func (s *Service) Preflight(ctx context.Context, project *store.Project, req Request) (PreflightResult, Paths, error) {
	var res PreflightResult
	var paths Paths

	if project == nil {
		return res, paths, store.ErrNotFound
	}

	// 1. Linked project check.
	if project.IsLinkedOrigin() || project.ProjectType == store.ProjectTypeLinked {
		res.add(PreflightCheck{
			Check:  CheckLinkedProject,
			Status: CheckStatusBlock,
			Detail: "linked projects cannot be migrated in place; only hub-managed projects are supported",
		})
	} else {
		res.add(PreflightCheck{
			Check:  CheckLinkedProject,
			Status: CheckStatusOK,
		})
	}

	// 2. Shared-workspace check.
	if project.SharingMode() != store.SharingModeSharedPlain {
		res.add(PreflightCheck{
			Check:  CheckNotSharedWorkspace,
			Status: CheckStatusBlock,
			Detail: fmt.Sprintf("project workspace mode is %q, expected %q", project.SharingMode(), store.SharingModeSharedPlain),
		})
	} else {
		res.add(PreflightCheck{
			Check:  CheckNotSharedWorkspace,
			Status: CheckStatusOK,
		})
	}

	// 3. Slice 1 scope: git shared-workspace projects are blocked with a clear
	// message until slice 2 adds git probe & dirty/unpushed checks.
	if project.GitRemote != "" {
		res.add(PreflightCheck{
			Check:  CheckGitSharedUnsupported,
			Status: CheckStatusBlock,
			Detail: "migrating git shared-workspace projects is not yet supported in this version; only non-git hub-managed projects are supported",
		})
	}

	// 4. Remote validity check (no network in slice 1).
	if req.GitRemote == "" {
		res.add(PreflightCheck{
			Check:  CheckRemoteInvalid,
			Status: CheckStatusBlock,
			Detail: "gitRemote is required for non-git projects",
		})
	} else if s.deps.ValidateGitRemote != nil {
		if msg := s.deps.ValidateGitRemote(req.GitRemote); msg != "" {
			res.add(PreflightCheck{
				Check:  CheckRemoteInvalid,
				Status: CheckStatusBlock,
				Detail: msg,
			})
		} else {
			res.add(PreflightCheck{
				Check:  CheckRemoteInvalid,
				Status: CheckStatusOK,
			})
		}
	}

	// 5. Active workspace migration check.
	if active, err := s.deps.Migrations.GetActiveProjectWorkspaceMigration(ctx, project.ID); err == nil && active != nil {
		res.add(PreflightCheck{
			Check:  CheckMigrationActive,
			Status: CheckStatusBlock,
			Detail: fmt.Sprintf("workspace migration %s is already active (state: %s)", active.ID, active.State),
		})
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return res, paths, fmt.Errorf("check active migration: %w", err)
	} else {
		res.add(PreflightCheck{
			Check:  CheckMigrationActive,
			Status: CheckStatusOK,
		})
	}

	// 6. Storage migration running check.
	if s.deps.IsStorageMigrationRunning != nil {
		running, err := s.deps.IsStorageMigrationRunning(ctx)
		if err != nil {
			return res, paths, fmt.Errorf("check storage migration: %w", err)
		}
		if running {
			res.add(PreflightCheck{
				Check:  CheckStorageMigrationRunning,
				Status: CheckStatusBlock,
				Detail: "project storage migration is currently running; retry after it completes",
			})
		} else {
			res.add(PreflightCheck{
				Check:  CheckStorageMigrationRunning,
				Status: CheckStatusOK,
			})
		}
	}

	// 7. Agent phase checks: transitioning (block), running (warn), unsupported runtime (block).
	agents, err := s.listAllProjectAgents(ctx, project.ID)
	if err != nil {
		return res, paths, fmt.Errorf("list project agents: %w", err)
	}
	reincarnatingSet := map[string]bool{}
	if s.deps.Reincarnations != nil {
		if activeIDs, rErr := s.deps.Reincarnations.HasActiveAgentReincarnation(ctx, project.ID); rErr == nil {
			for _, id := range activeIDs {
				reincarnatingSet[id] = true
			}
		}
	}

	var transitioning []string
	var running []string
	var unsupportedRuntime []string
	allowlist := s.supportedRunningRuntimes()

	for _, ag := range agents {
		label := ag.Slug
		if label == "" {
			label = ag.ID
		}
		if IsTransitioningPhase(ag.Phase) || ag.DeletionState != "" || reincarnatingSet[ag.ID] {
			transitioning = append(transitioning, label)
			continue
		}
		if IsRunningPhase(ag.Phase) {
			running = append(running, label)
			rt := strings.ToLower(strings.TrimSpace(ag.Runtime))
			if rt == "" || !allowlist[rt] {
				rtLabel := rt
				if rtLabel == "" {
					rtLabel = "unknown"
				}
				unsupportedRuntime = append(unsupportedRuntime, fmt.Sprintf("%s (%s)", label, rtLabel))
			}
		}
	}
	sort.Strings(transitioning)
	sort.Strings(running)
	sort.Strings(unsupportedRuntime)

	if len(transitioning) > 0 {
		res.add(PreflightCheck{
			Check:  CheckAgentsTransitioning,
			Status: CheckStatusBlock,
			Detail: fmt.Sprintf("%d agent(s) are transitioning; retry once settled", len(transitioning)),
			Agents: transitioning,
		})
	} else {
		res.add(PreflightCheck{
			Check:  CheckAgentsTransitioning,
			Status: CheckStatusOK,
		})
	}

	if len(unsupportedRuntime) > 0 {
		res.add(PreflightCheck{
			Check:  CheckRunningUnsupportedRuntime,
			Status: CheckStatusBlock,
			Detail: fmt.Sprintf("stop running agent(s) on unsupported runtime(s) before migrating: %s", strings.Join(unsupportedRuntime, ", ")),
			Agents: unsupportedRuntime,
		})
	}

	if len(running) > 0 {
		res.add(PreflightCheck{
			Check:  CheckRunningAgents,
			Status: CheckStatusWarn,
			Detail: fmt.Sprintf("%d running agent(s) will keep using the old workspace mount (now %s) until their next restart", len(running), req.PreserveAs),
			Agents: running,
		})
	}

	// 8. Declared shared-dir collision check.
	declaredConflict := false
	for _, sd := range project.SharedDirs {
		if sd.Name == req.PreserveAs {
			declaredConflict = true
			break
		}
	}

	// 9. Resolve paths & inspect filesystem (source, dest conflict, same-FS, local warn, perms warn).
	if s.deps.ResolvePaths != nil {
		resolved, pErr := s.deps.ResolvePaths(ctx, project, req.PreserveAs)
		if pErr != nil {
			res.add(PreflightCheck{
				Check:  CheckSourceMissing,
				Status: CheckStatusBlock,
				Detail: fmt.Sprintf("cannot resolve workspace paths: %v", pErr),
			})
			return res, paths, nil
		}
		paths = resolved

		mover := s.mover()
		destExists, dErr := mover.DirExists(paths.Dest)
		if dErr != nil {
			return res, paths, fmt.Errorf("stat preserve destination: %w", dErr)
		}
		if declaredConflict || destExists {
			detail := fmt.Sprintf("shared directory %q already exists", req.PreserveAs)
			if declaredConflict && !destExists {
				detail = fmt.Sprintf("shared directory %q is already declared on this project", req.PreserveAs)
			}
			res.add(PreflightCheck{
				Check:  CheckPreserveDirConflict,
				Status: CheckStatusBlock,
				Detail: detail,
			})
		} else {
			res.add(PreflightCheck{
				Check:  CheckPreserveDirConflict,
				Status: CheckStatusOK,
			})
		}

		srcExists, sErr := mover.DirExists(paths.Source)
		if sErr != nil {
			return res, paths, fmt.Errorf("stat source workspace: %w", sErr)
		}
		if !srcExists {
			res.add(PreflightCheck{
				Check:  CheckSourceMissing,
				Status: CheckStatusBlock,
				Detail: "project workspace directory does not exist on disk",
			})
		} else {
			res.add(PreflightCheck{
				Check:  CheckSourceMissing,
				Status: CheckStatusOK,
			})

			if paths.CrossFSSplit {
				res.add(PreflightCheck{
					Check:  CheckCrossFilesystem,
					Status: CheckStatusBlock,
					Detail: "workspace and shared directories are configured on separate filesystems; cross-filesystem copy is not supported in v1",
				})
			} else {
				sameFS, fsErr := mover.SameFilesystem(paths.Source, paths.SharedDirsParent)
				if fsErr != nil {
					return res, paths, fmt.Errorf("check same filesystem: %w", fsErr)
				}
				if !sameFS {
					res.add(PreflightCheck{
						Check:  CheckCrossFilesystem,
						Status: CheckStatusBlock,
						Detail: "workspace and shared-dirs sit on different filesystems; cross-filesystem migration is not supported in v1",
					})
				} else {
					res.add(PreflightCheck{
						Check:  CheckCrossFilesystem,
						Status: CheckStatusOK,
					})
				}
			}

			if !paths.LocalBackend && paths.OwnerGID >= 0 {
				irregular, permErr := mover.CountIrregularPermissions(paths.Source, paths.OwnerGID)
				if permErr == nil && irregular > 0 {
					res.add(PreflightCheck{
						Check:  CheckPermissionsIrregular,
						Status: CheckStatusWarn,
						Detail: fmt.Sprintf("%d entry/entries in the workspace may not be writable by the agent group", irregular),
					})
				}
			}
		}

		if paths.LocalBackend {
			res.add(PreflightCheck{
				Check:  CheckLocalBackendSingleBroker,
				Status: CheckStatusWarn,
				Detail: fmt.Sprintf("on the local storage backend, %s exists only on the hub host and its co-located broker; remote brokers will see an empty %s directory", req.PreserveAs, req.PreserveAs),
			})
		}
	} else if declaredConflict {
		res.add(PreflightCheck{
			Check:  CheckPreserveDirConflict,
			Status: CheckStatusBlock,
			Detail: fmt.Sprintf("shared directory %q is already declared on this project", req.PreserveAs),
		})
	}

	return res, paths, nil
}

func (s *Service) listAllProjectAgents(ctx context.Context, projectID string) ([]store.Agent, error) {
	var all []store.Agent
	cursor := ""
	for {
		page, err := s.deps.Agents.ListAgents(ctx, store.AgentFilter{ProjectID: projectID}, store.ListOptions{
			Limit:          500,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.NextCursor == "" || page.NextCursor == cursor {
			return all, nil
		}
		cursor = page.NextCursor
	}
}
