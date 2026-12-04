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
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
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
	if req.DefaultBranch != "" {
		if err := validateDefaultBranch(req.DefaultBranch); err != nil {
			return fmt.Errorf("%w: defaultBranch: %v", ErrInvalidRequest, err)
		}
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
	switch req.Reincarnate {
	case ReincarnateScopeNone, ReincarnateScopeRunning, ReincarnateScopeAll:
	default:
		return fmt.Errorf("%w: reincarnate must be one of %q, %q, or %q",
			ErrInvalidRequest, ReincarnateScopeNone, ReincarnateScopeRunning, ReincarnateScopeAll)
	}
	return nil
}

// ValidateBatchReincarnateScope normalizes and validates the scope field for
// POST /api/v1/projects/{id}/workspace-migrations/{mid}/reincarnate.
// Empty defaults to "running".
func ValidateBatchReincarnateScope(scope string) (string, error) {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return ReincarnateScopeRunning, nil
	}
	switch scope {
	case ReincarnateScopeRunning, ReincarnateScopeAll:
		return scope, nil
	default:
		return "", fmt.Errorf("%w: scope must be %q or %q",
			ErrInvalidRequest, ReincarnateScopeRunning, ReincarnateScopeAll)
	}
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

// agentClassification is the shared classification of a project's agents used
// by both Preflight and the post-claim recheck in execute so both enforce
// identical transitioning, reincarnation, and default-deny runtime gates.
type agentClassification struct {
	transitioning      []string
	blockedDeletions   []string
	running            []string
	unsupportedRuntime []string
}

// runtimeRequiresLinuxBroker reports whether a running agent on rt depends on
// verified Linux host rename/mount semantics (docker, podman) and therefore
// requires the agent's broker host OS to be positively identified as "linux".
func runtimeRequiresLinuxBroker(rt string) bool {
	return rt == "docker" || rt == "podman"
}

// classifyAgents partitions agents into transitioning (including in-flight
// reincarnations, in-flight launches/start claims, and active deletions),
// failed/held deletions, and agents that may still hold a live container
// (PhaseRunning or ContainerStatusStopQueued) along with any whose runtime
// (or broker host OS, for docker/podman) is not allowed.
func classifyAgents(agents []store.Agent, allowlist map[string]bool, brokerOS func(string) string) agentClassification {
	var cls agentClassification
	for _, ag := range agents {
		label := ag.Slug
		if label == "" {
			label = ag.ID
		}
		if ag.DeletionState == "failed" || ag.DeletionState == "held" {
			cls.blockedDeletions = append(cls.blockedDeletions, fmt.Sprintf("%s (%s)", label, ag.DeletionState))
			continue
		}
		if IsTransitioningPhase(ag.Phase) || ag.DeletionState != "" || store.ReincarnationInFlight(ag.ReincarnationState) || ag.IsInFlight() || ag.StartClaimID != "" {
			cls.transitioning = append(cls.transitioning, label)
			continue
		}
		if IsRunningPhase(ag.Phase) || ag.ContainerStatus == store.ContainerStatusStopQueued {
			cls.running = append(cls.running, label)
			rt := strings.ToLower(strings.TrimSpace(ag.Runtime))
			if rt == "" || !allowlist[rt] {
				rtLabel := rt
				if rtLabel == "" {
					rtLabel = "unknown"
				}
				cls.unsupportedRuntime = append(cls.unsupportedRuntime, fmt.Sprintf("%s (%s)", label, rtLabel))
				continue
			}
			if runtimeRequiresLinuxBroker(rt) {
				osName := ""
				if brokerOS != nil {
					osName = strings.ToLower(strings.TrimSpace(brokerOS(ag.RuntimeBrokerID)))
				}
				if osName != "linux" {
					osLabel := osName
					if osLabel == "" {
						osLabel = "unknown-os"
					}
					cls.unsupportedRuntime = append(cls.unsupportedRuntime, fmt.Sprintf("%s (%s on %s)", label, rt, osLabel))
				}
			}
		}
	}
	sort.Strings(cls.transitioning)
	sort.Strings(cls.blockedDeletions)
	sort.Strings(cls.running)
	sort.Strings(cls.unsupportedRuntime)
	return cls
}

// transitioningBlock returns whether cls blocks on transitioning or
// failed/held-deletion agents, together with a human-readable detail and the
// combined sorted agent list.
func transitioningBlock(cls agentClassification) (bool, string, []string) {
	if len(cls.transitioning) == 0 && len(cls.blockedDeletions) == 0 {
		return false, "", nil
	}
	var all []string
	all = append(all, cls.blockedDeletions...)
	all = append(all, cls.transitioning...)
	switch {
	case len(cls.blockedDeletions) > 0 && len(cls.transitioning) > 0:
		return true, fmt.Sprintf("%d agent(s) have a failed/held deletion (resolve before migrating) and %d agent(s) are transitioning (retry once settled)", len(cls.blockedDeletions), len(cls.transitioning)), all
	case len(cls.blockedDeletions) > 0:
		return true, fmt.Sprintf("%d agent(s) have a failed/held deletion; resolve before migrating: %s", len(cls.blockedDeletions), strings.Join(cls.blockedDeletions, ", ")), all
	default:
		return true, fmt.Sprintf("%d agent(s) are transitioning; retry once settled", len(cls.transitioning)), all
	}
}

func (r *PreflightResult) add(c PreflightCheck) {
	r.Checks = append(r.Checks, c)
	if c.Status == CheckStatusBlock && !r.Blocked {
		r.Blocked = true
		r.BlockCode = c.Check
	}
}

// Preflight evaluates all workspace migration preflight checks without mutating state.
func (s *Service) Preflight(ctx context.Context, project *store.Project, req Request) (PreflightResult, Paths, error) {
	return s.preflight(ctx, project, "", req)
}

func (s *Service) preflight(ctx context.Context, project *store.Project, initiatorID string, req Request) (PreflightResult, Paths, error) {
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

	// 3. Remote validity and existing-remote matching (§1 API, §2).
	rawRemote := req.GitRemote
	if project.GitRemote != "" {
		if rawRemote == "" {
			if cl := strings.TrimSpace(project.Labels[store.LabelCloneURL]); cl != "" {
				rawRemote = cl
			} else {
				rawRemote = project.GitRemote
			}
		} else if isSchemelessCanonicalRemote(rawRemote) {
			// Canonical schemeless remote (including host:port/org/repo)
			// supplied on an existing git project: preserve the project's
			// clone-url label (e.g. SSH) if it matches.
			if cl := strings.TrimSpace(project.Labels[store.LabelCloneURL]); cl != "" &&
				normalizeRemoteForCompare(rawRemote) == normalizeRemoteForCompare(project.GitRemote) {
				rawRemote = cl
			}
		}
	}

	remoteValid := false
	var normRemote string
	var probeCloneURL string
	if rawRemote == "" {
		res.add(PreflightCheck{
			Check:  CheckRemoteInvalid,
			Status: CheckStatusBlock,
			Detail: "gitRemote is required for non-git projects",
		})
	} else if s.deps.ValidateGitRemote != nil {
		if msg := s.deps.ValidateGitRemote(rawRemote); msg != "" {
			res.add(PreflightCheck{
				Check:  CheckRemoteInvalid,
				Status: CheckStatusBlock,
				Detail: msg,
			})
		} else {
			remoteValid = true
		}
	} else {
		remoteValid = true
	}

	if remoteValid {
		normRemote = normalizeRemoteForCompare(rawRemote)
		if project.GitRemote != "" {
			existingNorm := normalizeRemoteForCompare(project.GitRemote)
			if normRemote != existingNorm {
				remoteValid = false
				res.add(PreflightCheck{
					Check:  CheckRemoteInvalid,
					Status: CheckStatusBlock,
					Detail: fmt.Sprintf("gitRemote %q must match the project's existing remote %q", normRemote, existingNorm),
				})
			}
		}
	}

	if remoteValid {
		res.add(PreflightCheck{
			Check:  CheckRemoteInvalid,
			Status: CheckStatusOK,
		})
		if s.deps.DeriveGitConfig != nil {
			var cloneCfg *api.GitCloneConfig
			normRemote, _, cloneCfg = s.deps.DeriveGitConfig(rawRemote, req.DefaultBranch)
			if cloneCfg != nil && cloneCfg.URL != "" {
				probeCloneURL = cloneCfg.URL
			}
		}
		if probeCloneURL == "" {
			probeCloneURL = rawRemote
		}
		res.ResolvedGitRemote = normRemote
		res.ResolvedRawRemote = rawRemote
	}

	// 4. Remote reachability and default branch resolution (§1 API, §2).
	fallbackBranch := req.DefaultBranch
	if fallbackBranch == "" {
		if b := strings.TrimSpace(project.Labels[store.LabelDefaultBranch]); b != "" {
			fallbackBranch = b
		} else {
			fallbackBranch = DefaultBranch
		}
	}
	res.ResolvedDefaultBranch = fallbackBranch

	if remoteValid && s.deps.GitProbe != nil {
		probeRes, pErr := s.deps.GitProbe.ProbeRemote(ctx, RemoteProbeInput{
			Project:          project,
			InitiatorID:      initiatorID,
			RemoteURL:        probeCloneURL,
			NormalizedRemote: normRemote,
			Branch:           req.DefaultBranch,
		})
		if pErr != nil {
			return res, paths, fmt.Errorf("probe git remote: %w", pErr)
		}
		if probeRes.CredentialsUnverified {
			detail := probeRes.Detail
			if detail == "" {
				detail = "remote reachability could not be verified because only a user-scoped git secret is configured (resolved at agent dispatch)"
			}
			res.add(PreflightCheck{
				Check:  CheckCredentialsUnverified,
				Status: CheckStatusWarn,
				Detail: detail,
			})
			if probeRes.ResolvedBranch != "" {
				res.ResolvedDefaultBranch = probeRes.ResolvedBranch
			}
		} else if !probeRes.Reachable {
			detail := probeRes.Detail
			if detail == "" {
				detail = fmt.Sprintf("git remote %s is unreachable", normRemote)
			}
			res.add(PreflightCheck{
				Check:  CheckRemoteUnreachable,
				Status: CheckStatusBlock,
				Detail: detail,
			})
		} else {
			res.add(PreflightCheck{
				Check:  CheckRemoteUnreachable,
				Status: CheckStatusOK,
			})
			resolvedBranch := probeRes.ResolvedBranch
			if resolvedBranch == "" {
				resolvedBranch = fallbackBranch
			}
			res.ResolvedDefaultBranch = resolvedBranch
			if !probeRes.BranchExists {
				res.add(PreflightCheck{
					Check:  CheckBranchMissing,
					Status: CheckStatusBlock,
					Detail: fmt.Sprintf("branch %q was not found on remote %s (the remote must already have the default branch)", resolvedBranch, normRemote),
				})
			} else {
				res.add(PreflightCheck{
					Check:  CheckBranchMissing,
					Status: CheckStatusOK,
				})
			}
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

	// 7. Agent phase checks: transitioning/reincarnating/failed-deletion (block),
	// running / stop_queued (warn), unsupported runtime (block, default-deny).
	agents, err := s.listAllProjectAgents(ctx, project.ID)
	if err != nil {
		return res, paths, fmt.Errorf("list project agents: %w", err)
	}
	cls := classifyAgents(agents, s.supportedRunningRuntimes(), s.deps.BrokerOS)

	if blocked, detail, affected := transitioningBlock(cls); blocked {
		res.add(PreflightCheck{
			Check:  CheckAgentsTransitioning,
			Status: CheckStatusBlock,
			Detail: detail,
			Agents: affected,
		})
	} else {
		res.add(PreflightCheck{
			Check:  CheckAgentsTransitioning,
			Status: CheckStatusOK,
		})
	}

	if len(cls.unsupportedRuntime) > 0 {
		res.add(PreflightCheck{
			Check:  CheckRunningUnsupportedRuntime,
			Status: CheckStatusBlock,
			Detail: fmt.Sprintf("stop running agent(s) on unsupported runtime(s) before migrating: %s", strings.Join(cls.unsupportedRuntime, ", ")),
			Agents: cls.unsupportedRuntime,
		})
	}

	if len(cls.running) > 0 {
		res.add(PreflightCheck{
			Check:  CheckRunningAgents,
			Status: CheckStatusWarn,
			Detail: fmt.Sprintf("%d running agent(s) will keep using the old workspace mount (now %s) until their next restart", len(cls.running), req.PreserveAs),
			Agents: cls.running,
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

			// Read-only git workspace inspection for dirty files and unpushed
			// commits (§1, §2). Only run on git shared-workspace projects when
			// no agents are active (running or transitioning). Non-git projects
			// never run hub-side git status.
			if s.deps.GitProbe != nil {
				switch {
				case project.GitRemote == "":
					res.add(PreflightCheck{
						Check:  CheckWorkspaceGitInspectSkipped,
						Status: CheckStatusWarn,
						Detail: "workspace git inspection skipped for non-git project",
					})
				case project.SharingMode() != store.SharingModeSharedPlain || project.IsLinkedOrigin() || project.ProjectType == store.ProjectTypeLinked:
					res.add(PreflightCheck{
						Check:  CheckWorkspaceGitInspectSkipped,
						Status: CheckStatusWarn,
						Detail: "workspace git inspection skipped because project is not a hub-managed shared-plain workspace",
					})
				case len(cls.running) > 0 || len(cls.transitioning) > 0 || len(cls.blockedDeletions) > 0:
					res.add(PreflightCheck{
						Check:  CheckWorkspaceGitInspectSkipped,
						Status: CheckStatusWarn,
						Detail: "workspace git inspection skipped while agents are active; uncommitted changes and unpushed commits could not be verified",
					})
				default:
					wsStatus, wsErr := s.deps.GitProbe.InspectWorkspace(ctx, paths.Source)
					if wsErr != nil {
						res.add(PreflightCheck{
							Check:  CheckWorkspaceGitInspectSkipped,
							Status: CheckStatusWarn,
							Detail: "workspace git inspection skipped; uncommitted changes and unpushed commits could not be verified",
						})
					} else if wsStatus.IsGitRepo {
						if wsStatus.InspectSkippedReason != "" {
							res.add(PreflightCheck{
								Check:  CheckWorkspaceGitInspectSkipped,
								Status: CheckStatusWarn,
								Detail: fmt.Sprintf("workspace git inspection skipped (%s); uncommitted changes and unpushed commits could not be verified", wsStatus.InspectSkippedReason),
							})
						}
						if wsStatus.UncommittedChanges > 0 {
							res.add(PreflightCheck{
								Check:  CheckUncommittedChanges,
								Status: CheckStatusWarn,
								Detail: fmt.Sprintf("workspace has %d uncommitted change(s); all files will be preserved in %s (nothing is pushed)", wsStatus.UncommittedChanges, req.PreserveAs),
							})
						}
						if wsStatus.UnpushedCommits > 0 {
							res.add(PreflightCheck{
								Check:  CheckUnpushedCommits,
								Status: CheckStatusWarn,
								Detail: fmt.Sprintf("workspace has %d unpushed commit(s); local git history will be preserved in %s (nothing is pushed)", wsStatus.UnpushedCommits, req.PreserveAs),
							})
						}
					}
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

// normalizeRemoteForCompare strips embedded URL credentials before trimming and
// normalizing so preflight matching, Step 1 rechecks, and replay checks agree
// with DeriveGitConfig (e.g. "https://git@github.com:8443/org/repo" normalizes
// to "github.com:8443/org/repo", never "github.com/8443/org/repo").
func normalizeRemoteForCompare(raw string) string {
	return util.NormalizeGitRemote(util.StripGitURLCredentials(strings.TrimSpace(raw)))
}

// isSchemelessCanonicalRemote reports whether raw is a schemeless canonical
// remote (such as "github.com/org/repo" or "git.example.com:8443/org/repo"),
// distinguishing it from scheme URLs ("https://...", "ssh://...") and SCP-style
// SSH remotes ("git@host:org/repo").
func isSchemelessCanonicalRemote(raw string) bool {
	if strings.Contains(raw, "://") {
		return false
	}
	if prefix, _, hasColon := strings.Cut(raw, ":"); hasColon {
		if !strings.Contains(prefix, "/") && strings.Contains(prefix, "@") {
			return false
		}
	}
	return true
}

// validateDefaultBranch checks that a non-empty branch name is a safe git
// branch name (accepting valid non-ASCII UTF-8) without control/whitespace
// characters, glob characters, or ref-traversal syntax.
func validateDefaultBranch(branch string) error {
	if len(branch) > 255 {
		return fmt.Errorf("exceeds 255 characters")
	}
	if !utf8.ValidString(branch) {
		return fmt.Errorf("must be valid UTF-8")
	}
	for _, r := range branch {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("contains disallowed control or whitespace characters")
		}
	}
	if strings.ContainsAny(branch, "*?[\\~^:") {
		return fmt.Errorf("contains disallowed git ref characters")
	}
	if strings.Contains(branch, "..") || strings.Contains(branch, "@{") || strings.Contains(branch, "//") {
		return fmt.Errorf("contains disallowed ref sequence")
	}
	if branch == "@" || strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") || strings.HasSuffix(branch, ".") || strings.HasSuffix(branch, ".lock") {
		return fmt.Errorf("invalid git branch name")
	}
	return nil
}
