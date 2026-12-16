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

package projectremote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/gitref"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/provision"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// Handlers serves PUT /api/v1/projects/{id}/git-remote.
type Handlers struct {
	deps Deps
}

// NewHandlers constructs a projectremote Handlers instance.
func NewHandlers(deps Deps) *Handlers {
	return &Handlers{deps: deps}
}

type githubInstallationBinding struct {
	InstallationID int64     `json:"installation_id"`
	Remote         string    `json:"remote"`
	BoundBy        string    `json:"bound_by"`
	BoundAt        time.Time `json:"bound_at"`
}

// HandleGitRemote handles PUT /api/v1/projects/{id}/git-remote.
func (h *Handlers) HandleGitRemote(w http.ResponseWriter, r *http.Request, projectID string) {
	if r.Method != http.MethodPut {
		apierr.MethodNotAllowed(w, http.MethodPut)
		return
	}

	ctx := r.Context()
	st := h.deps.Store()

	project, err := st.GetProject(ctx, projectID)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	if !h.deps.AuthorizeProjectUpdate(w, r, project) {
		return
	}

	if !h.checkProjectEligible(w, ctx, st, project) {
		return
	}

	var req UpdateProjectGitRemoteRequest
	if err := apierr.ReadJSON(r, &req); err != nil {
		apierr.BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	// Validate remote URL and derive normalized GitRemote / CloneURL / SourceURL.
	derived, valErr := ValidateAndDeriveGitConfig(req.GitRemote)
	if valErr != nil {
		apierr.ValidationError(w, valErr.Message, map[string]interface{}{"field": valErr.Field})
		return
	}

	// Enforce the operator clone-host allow-list before dry-run or commit.
	if err := config.CheckCloneHostAllowed(derived.CloneURL, h.deps.AllowedCloneHosts()); err != nil {
		apierr.WriteError(w, http.StatusUnprocessableEntity, apierr.ErrCodeInvalidRequest, err.Error(), nil)
		return
	}

	// Validate optional defaultBranch.
	nextDefaultBranch := existingDefaultBranch(project)
	defaultBranchExplicit := false
	clearDefaultBranch := false
	if req.DefaultBranch != nil {
		defaultBranchExplicit = true
		trimmedBranch := strings.TrimSpace(*req.DefaultBranch)
		if trimmedBranch == "" {
			clearDefaultBranch = true
			nextDefaultBranch = DefaultBranchFallback
		} else {
			if err := gitref.ValidBranch(trimmedBranch); err != nil {
				apierr.ValidationError(w, "Invalid defaultBranch: "+err.Error(), map[string]interface{}{"field": "defaultBranch"})
				return
			}
			nextDefaultBranch = trimmedBranch
		}
	}

	reconcileAgents := true
	if req.ReconcileAgents != nil {
		reconcileAgents = *req.ReconcileAgents
	}

	ghHost := h.deps.GitHubAppWebHost()
	prev := snapshotProjectRemote(project, ghHost)
	nextProvider := ""
	nextSCMRepo, hasNextSCMRepo := ParseSCMRemote(derived.GitRemote, ghHost)
	if hasNextSCMRepo {
		nextProvider = string(nextSCMRepo.Provider)
	}
	next := RemoteSnapshot{
		GitRemote:     derived.GitRemote,
		CloneURL:      derived.CloneURL,
		SourceURL:     derived.SourceURL,
		DefaultBranch: nextDefaultBranch,
		Provider:      nextProvider,
		Transport:     derived.Transport,
	}

	oldNorm := util.NormalizeGitRemote(project.GitRemote)
	newNorm := derived.GitRemote
	sameRepo := oldNorm == newNorm
	changeKind := ClassifyChange(prev, next, ghHost)

	// If githubInstallationId is supplied, enforce Hub admin permission and validate
	// the installation against the new remote before dry-run or commit.
	var adminBoundBy string
	if req.GitHubInstallationID != nil {
		if !h.deps.EnforceGitHubBindPermission(w, r) {
			return
		}
		caller, ok := h.deps.CallerIdentity(ctx)
		if !ok || caller.UserID == "" {
			apierr.Forbidden(w)
			return
		}
		adminBoundBy = caller.UserID
		if !h.validateAdminGitHubBind(w, ctx, st, newNorm, ghHost, *req.GitHubInstallationID) {
			return
		}
	}

	// Build impact report (preflight) from current project state.
	ghImpact := h.analyzeGitHubImpact(ctx, r, st, project, newNorm, ghHost, sameRepo, req.GitHubInstallationID)
	scmImpact := h.analyzeSCMImpact(ctx, st, project, derived, nextSCMRepo, hasNextSCMRepo)
	agentsList, err := listAllProjectAgents(ctx, st, project.ID)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	agentImpact := analyzeAgents(agentsList, oldNorm, reconcileAgents)
	wsImpact := h.analyzeWorkspace(ctx, st, project, derived.CloneURL, agentImpact.Running)

	resp := UpdateProjectGitRemoteResponse{
		Applied:    false,
		ChangeKind: changeKind,
		Previous:   prev,
		Next:       next,
		GitHubApp:  ghImpact,
		SCM:        scmImpact,
		Agents:     agentImpact,
		Workspace:  wsImpact,
	}

	if req.DryRun {
		apierr.WriteJSON(w, http.StatusOK, resp)
		return
	}

	// Commit atomically inside a transaction.
	var (
		updatedProject  *store.Project
		reconciledCount int
		txAbortedErr    error
	)

	// Invalidate association cache before and after commit so no concurrent mint
	// observes a stale positive result across the transition.
	h.deps.InvalidateGitHubAssociation(project.ID)

	txErr := st.WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockProjectForMembership(ctx, project.ID); err != nil {
			return err
		}
		latest, err := tx.GetProject(ctx, project.ID)
		if err != nil {
			return err
		}
		if latest.GitRemote == "" || h.deps.IsGlobalHubProject(latest.Slug) {
			txAbortedErr = errProjectIneligible
			return errProjectIneligible
		}

		latestOldNorm := util.NormalizeGitRemote(latest.GitRemote)
		latestSameRepo := latestOldNorm == newNorm

		latest.GitRemote = newNorm
		if latest.Labels == nil {
			latest.Labels = make(map[string]string)
		} else {
			latest.Labels = maps.Clone(latest.Labels)
		}
		latest.Labels[store.LabelCloneURL] = derived.CloneURL
		if derived.SourceURL != "" {
			latest.Labels[store.LabelSourceURL] = derived.SourceURL
		} else {
			delete(latest.Labels, store.LabelSourceURL)
		}
		if defaultBranchExplicit {
			if clearDefaultBranch {
				delete(latest.Labels, store.LabelDefaultBranch)
			} else {
				latest.Labels[store.LabelDefaultBranch] = nextDefaultBranch
			}
		}

		var (
			extraReposChanged bool
			prevExtraRepos    []store.GitHubExtraRepo
			nextExtraRepos    []store.GitHubExtraRepo
		)
		if !latestSameRepo {
			prevExtraRepos = latest.GitHubExtraRepos
			var err error
			nextExtraRepos, extraReposChanged, err = h.applyGitHubRemoteTransition(latest, newNorm, ghHost, req.GitHubInstallationID, adminBoundBy)
			if err != nil {
				return err
			}
		} else if req.GitHubInstallationID != nil {
			if err := h.stampAdminGitHubBinding(latest, newNorm, *req.GitHubInstallationID, adminBoundBy); err != nil {
				return err
			}
		}

		if extraReposChanged {
			if _, err := tx.UpdateProjectGitHubExtraRepos(ctx, latest.ID, store.HashGitHubExtraRepos(prevExtraRepos), nextExtraRepos); err != nil {
				return err
			}
		}

		if err := tx.UpdateProject(ctx, latest); err != nil {
			return err
		}

		if reconcileAgents {
			txAgents, err := listAllProjectAgents(ctx, tx, latest.ID)
			if err != nil {
				return err
			}
			branchChanged := nextDefaultBranch != prev.DefaultBranch
			for i := range txAgents {
				ag := &txAgents[i]
				if !agentMatchesRemote(ag, latestOldNorm) {
					continue
				}
				ag.AppliedConfig.GitClone.URL = derived.CloneURL
				if branchChanged {
					ag.AppliedConfig.GitClone.Branch = nextDefaultBranch
				}
				if err := tx.UpdateAgent(ctx, ag); err != nil {
					return err
				}
				reconciledCount++
			}
		}

		updatedProject = latest
		return nil
	})
	if errors.Is(txErr, errProjectIneligible) || errors.Is(txAbortedErr, errProjectIneligible) {
		apierr.WriteError(w, http.StatusUnprocessableEntity, apierr.ErrCodeUnprocessable,
			"project is not eligible for git remote update", nil)
		return
	}
	if txErr != nil {
		apierr.WriteErrorFromErr(w, txErr, "")
		return
	}

	h.deps.InvalidateGitHubAssociation(updatedProject.ID)

	// Post-commit auto-association when moving to a different repo on the configured
	// GitHub host without an explicit admin binding.
	if !sameRepo && req.GitHubInstallationID == nil {
		if _, _, onGitHub := githubapp.RemoteOwnerRepo(newNorm, ghHost); onGitHub {
			if assocID, refreshed := h.deps.AutoAssociateGitHubInstallation(ctx, updatedProject.ID, newNorm); assocID != nil {
				resp.GitHubApp.NewInstallationID = assocID
				if refreshed != nil {
					updatedProject = refreshed
				}
			}
		}
	}

	if updatedProject.GitHubInstallationID != nil {
		idCopy := *updatedProject.GitHubInstallationID
		resp.GitHubApp.NewInstallationID = &idCopy
	} else {
		resp.GitHubApp.NewInstallationID = nil
	}

	if reconcileAgents {
		resp.Agents.Reconciled = reconciledCount
		resp.Agents.Stale = 0
	} else {
		resp.Agents.Reconciled = 0
	}

	resp.Applied = true
	resp.Project = updatedProject

	h.deps.PublishProjectUpdated(ctx, updatedProject)
	h.emitAuditEvent(ctx, r, updatedProject.ID, prev.GitRemote, next.GitRemote, changeKind, resp.GitHubApp.WillUnbind, resp.GitHubApp.NewInstallationID, int64(resp.Agents.Reconciled))

	apierr.WriteJSON(w, http.StatusOK, resp)
}

var errProjectIneligible = errors.New("project ineligible for git remote update")

func (h *Handlers) checkProjectEligible(w http.ResponseWriter, ctx context.Context, st store.Store, project *store.Project) bool {
	if h.deps.IsGlobalHubProject(project.Slug) {
		apierr.WriteError(w, http.StatusUnprocessableEntity, apierr.ErrCodeUnprocessable,
			"global hub project does not support updating a git remote", nil)
		return false
	}
	if strings.TrimSpace(project.GitRemote) == "" {
		apierr.WriteError(w, http.StatusUnprocessableEntity, apierr.ErrCodeUnprocessable,
			"project does not have a git remote; converting a non-git project is not supported by this endpoint", nil)
		return false
	}
	if active, err := st.GetActiveProjectWorkspaceMigration(ctx, project.ID); err == nil && active != nil {
		apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeWorkspaceMigrationInProgress,
			"cannot update git remote while a workspace migration is in progress", nil)
		return false
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		apierr.WriteErrorFromErr(w, err, "")
		return false
	}
	return true
}

func (h *Handlers) validateAdminGitHubBind(
	w http.ResponseWriter,
	ctx context.Context,
	st store.Store,
	newNorm, ghHost string,
	installationID int64,
) bool {
	if installationID <= 0 {
		apierr.ValidationError(w, "githubInstallationId must be a positive integer", map[string]interface{}{"field": "githubInstallationId"})
		return false
	}
	owner, _, ok := githubapp.RemoteOwnerRepo(newNorm, ghHost)
	if !ok {
		apierr.WriteError(w, http.StatusUnprocessableEntity, apierr.ErrCodeValidationError,
			fmt.Sprintf("new git remote is not an owner/repo on the configured GitHub host %q", ghHost), nil)
		return false
	}
	inst, err := st.GetGitHubInstallation(ctx, installationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.WriteError(w, http.StatusNotFound, apierr.ErrCodeNotFound, "installation not found", nil)
			return false
		}
		apierr.WriteErrorFromErr(w, err, "")
		return false
	}
	if inst.Status != store.GitHubInstallationStatusActive {
		apierr.WriteError(w, http.StatusUnprocessableEntity, apierr.ErrCodeValidationError, "installation is not active", nil)
		return false
	}
	if inst.AccountLogin == "" || !strings.EqualFold(inst.AccountLogin, owner) {
		apierr.WriteError(w, http.StatusUnprocessableEntity, apierr.ErrCodeValidationError,
			fmt.Sprintf("installation belongs to account %q, not the repository owner %q", inst.AccountLogin, owner), nil)
		return false
	}
	return true
}

func (h *Handlers) applyGitHubRemoteTransition(
	project *store.Project,
	newNorm, ghHost string,
	adminInstallID *int64,
	adminBoundBy string,
) ([]store.GitHubExtraRepo, bool, error) {
	prevInstallID := project.GitHubInstallationID

	// Unconditionally delete any prior admin binding annotation when the repo changes.
	delete(project.Annotations, GitHubInstallationBindingAnnotation)

	if adminInstallID != nil {
		if err := h.stampAdminGitHubBinding(project, newNorm, *adminInstallID, adminBoundBy); err != nil {
			return nil, false, err
		}
		// Retain extra repos only if re-binding to the exact same installation ID,
		// minus any entry colliding with the new primary owner/repo.
		if prevInstallID != nil && *prevInstallID == *adminInstallID {
			owner, repo, ok := githubapp.RemoteOwnerRepo(newNorm, ghHost)
			newOwnerRepo := ""
			if ok {
				newOwnerRepo = owner + "/" + repo
			}
			kept := make([]store.GitHubExtraRepo, 0, len(project.GitHubExtraRepos))
			for _, er := range project.GitHubExtraRepos {
				if newOwnerRepo != "" && strings.EqualFold(er.Repo, newOwnerRepo) {
					continue
				}
				kept = append(kept, er)
			}
			changed := len(kept) != len(project.GitHubExtraRepos)
			project.GitHubExtraRepos = kept
			return kept, changed, nil
		}
		changed := len(project.GitHubExtraRepos) > 0
		project.GitHubExtraRepos = nil
		return nil, changed, nil
	}

	changed := len(project.GitHubExtraRepos) > 0
	project.GitHubInstallationID = nil
	project.GitHubAppStatus = nil
	project.GitHubExtraRepos = nil
	return nil, changed, nil
}

func (h *Handlers) stampAdminGitHubBinding(
	project *store.Project,
	newNorm string,
	installationID int64,
	boundBy string,
) error {
	binding, err := json.Marshal(githubInstallationBinding{
		InstallationID: installationID,
		Remote:         newNorm,
		BoundBy:        boundBy,
		BoundAt:        h.deps.Now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("marshal github installation binding: %w", err)
	}
	if project.Annotations == nil {
		project.Annotations = make(map[string]string)
	} else {
		project.Annotations = maps.Clone(project.Annotations)
	}
	project.Annotations[GitHubInstallationBindingAnnotation] = string(binding)
	h.deps.SetGitHubInstallationAssociation(project, installationID)
	return nil
}

func (h *Handlers) analyzeGitHubImpact(
	ctx context.Context,
	r *http.Request,
	st store.Store,
	project *store.Project,
	newNorm, ghHost string,
	sameRepo bool,
	adminInstallID *int64,
) GitHubAppImpact {
	impact := GitHubAppImpact{
		PreviouslyAssociated:  project.GitHubInstallationID != nil,
		BindableInstallations: []GitHubInstallationSummary{},
		ExtraReposCleared:     []string{},
	}
	if project.GitHubInstallationID != nil {
		v := *project.GitHubInstallationID
		impact.PreviousInstallationID = &v
	}

	if count, err := h.deps.CountActiveGitHubTriggers(ctx, project.ID); err == nil {
		impact.ActiveTriggerCount = count
	}

	if sameRepo {
		if adminInstallID != nil {
			v := *adminInstallID
			impact.NewInstallationID = &v
		} else if project.GitHubInstallationID != nil {
			v := *project.GitHubInstallationID
			impact.NewInstallationID = &v
		}
		return impact
	}

	// Different normalized repository.
	if adminInstallID != nil {
		v := *adminInstallID
		impact.NewInstallationID = &v
		if project.GitHubInstallationID != nil && *project.GitHubInstallationID == *adminInstallID {
			impact.WillUnbind = false
			owner, repo, ok := githubapp.RemoteOwnerRepo(newNorm, ghHost)
			newOwnerRepo := ""
			if ok {
				newOwnerRepo = owner + "/" + repo
			}
			for _, er := range project.GitHubExtraRepos {
				if newOwnerRepo != "" && strings.EqualFold(er.Repo, newOwnerRepo) {
					impact.ExtraReposCleared = append(impact.ExtraReposCleared, er.Repo)
				}
			}
		} else {
			impact.WillUnbind = impact.PreviouslyAssociated
			for _, er := range project.GitHubExtraRepos {
				impact.ExtraReposCleared = append(impact.ExtraReposCleared, er.Repo)
			}
		}
		return impact
	}

	impact.WillUnbind = impact.PreviouslyAssociated
	for _, er := range project.GitHubExtraRepos {
		impact.ExtraReposCleared = append(impact.ExtraReposCleared, er.Repo)
	}

	newOwner, newRepo, onGitHub := githubapp.RemoteOwnerRepo(newNorm, ghHost)
	if !onGitHub {
		return impact
	}

	newOwnerRepo := newOwner + "/" + newRepo
	installations, err := st.ListGitHubInstallations(ctx, store.GitHubInstallationFilter{
		Status: store.GitHubInstallationStatusActive,
	})
	if err != nil {
		return impact
	}

	canBind := h.deps.HasGitHubBindPermission(r)
	probeProject := *project
	probeProject.GitRemote = newNorm
	probeProject.GitHubInstallationID = nil
	if project.Annotations != nil {
		probeProject.Annotations = maps.Clone(project.Annotations)
		delete(probeProject.Annotations, GitHubInstallationBindingAnnotation)
	}

	for _, inst := range installations {
		if canBind && inst.AccountLogin != "" && strings.EqualFold(inst.AccountLogin, newOwner) {
			impact.BindableInstallations = append(impact.BindableInstallations, GitHubInstallationSummary{
				InstallationID: inst.InstallationID,
				AccountLogin:   inst.AccountLogin,
				AccountType:    inst.AccountType,
			})
		}
		if impact.AutoAssociateCandidate == nil && installationListsRepo(inst, newOwnerRepo) {
			if h.deps.CanAutoAssociateGitHubInstallation(ctx, &probeProject, inst.InstallationID) {
				impact.AutoAssociateCandidate = &GitHubInstallationSummary{
					InstallationID: inst.InstallationID,
					AccountLogin:   inst.AccountLogin,
					AccountType:    inst.AccountType,
				}
			}
		}
	}
	return impact
}

func installationListsRepo(inst store.GitHubInstallation, ownerRepo string) bool {
	for _, repo := range inst.Repositories {
		if strings.EqualFold(repo, ownerRepo) {
			return true
		}
	}
	return false
}

func (h *Handlers) analyzeSCMImpact(
	ctx context.Context,
	st store.Store,
	project *store.Project,
	derived DerivedGitConfig,
	repo scm.Repo,
	hasRepo bool,
) SCMImpact {
	provider := ""
	var expectedKeys []string
	if hasRepo {
		provider = string(repo.Provider)
		expectedKeys = expectedSCMSecretKeys(true, scmauth.Keys(repo), scmauth.DefaultKey(repo.Provider))
	}

	impact := SCMImpact{
		Provider:           provider,
		Transport:          derived.Transport,
		MatchingSecretKeys: []string{},
		ExpectedSecretKeys: []string{},
	}

	if len(expectedKeys) > 0 {
		impact.ExpectedSecretKeys = expectedKeys
		if existingKeys, err := h.deps.ListProjectSecretKeys(ctx, project.ID); err == nil {
			keySet := make(map[string]struct{}, len(existingKeys))
			for _, k := range existingKeys {
				keySet[k] = struct{}{}
			}
			for _, expected := range expectedKeys {
				if _, ok := keySet[expected]; ok {
					impact.MatchingSecretKeys = append(impact.MatchingSecretKeys, expected)
				}
			}
		}
	}

	if derived.Transport == TransportSSH && h.deps.ProjectSSHKeyEnabled() {
		if host, port, ok := provision.ParseSSHCloneHostPort(derived.CloneURL); ok {
			impact.SSHHost = host
			impact.SSHPort = port
			rowKnownHosts := ""
			if sshKey, err := st.GetProjectGitSSHKey(ctx, project.ID); err == nil && sshKey != nil {
				impact.SSHKeyConfigured = true
				rowKnownHosts = sshKey.KnownHosts
			}
			impact.SSHHostPinned = h.deps.ResolveSSHKnownHosts(rowKnownHosts, host, port)
		}
	}

	return impact
}

func expectedSCMSecretKeys(repoHas bool, conventionKeys []string, defaultKey string) []string {
	if !repoHas {
		return nil
	}
	seen := make(map[string]struct{}, len(conventionKeys)+1)
	out := make([]string, 0, len(conventionKeys)+1)
	for _, k := range conventionKeys {
		if k == "" {
			continue
		}
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	if defaultKey != "" {
		if _, dup := seen[defaultKey]; !dup {
			out = append(out, defaultKey)
		}
	}
	return out
}

func (h *Handlers) analyzeWorkspace(
	ctx context.Context,
	st store.Store,
	project *store.Project,
	newCloneURL string,
	runningAgents int,
) WorkspaceImpact {
	sharingMode := string(project.SharingMode())
	impact := WorkspaceImpact{
		SharingMode: sharingMode,
		ProjectType: project.ProjectType,
		Warnings:    []string{},
	}

	if providers, err := st.GetProjectProviders(ctx, project.ID); err == nil {
		for _, p := range providers {
			if p.LocalPath != "" && !strings.Contains(p.LocalPath, "/.scion/projects/") {
				impact.LocalCheckoutPath = p.LocalPath
				break
			}
		}
	}

	switch project.SharingMode() {
	case store.SharingModeWorktreePerAgent:
		if project.ProjectType == store.ProjectTypeLinked || impact.LocalCheckoutPath != "" {
			impact.Warnings = append(impact.Warnings, fmt.Sprintf(
				"Workstation-linked worktree checkout must update its local origin remote before starting agents: git remote set-url origin %s",
				newCloneURL,
			))
		} else {
			impact.Warnings = append(impact.Warnings,
				"Broker-managed worktree base clone retains its existing origin and git history and is not automatically re-cloned.",
			)
		}
	case store.SharingModeSharedPlain:
		impact.Warnings = append(impact.Warnings,
			"An already-provisioned shared workspace retains its existing .git/config origin and history; use Workspace Pull to fetch from the new remote.",
		)
	}

	if runningAgents > 0 {
		impact.Warnings = append(impact.Warnings, fmt.Sprintf(
			"%d running agent(s) will keep their in-container .git/config origin until updated manually or reincarnated.",
			runningAgents,
		))
	}

	return impact
}

func analyzeAgents(agents []store.Agent, oldNorm string, reconcile bool) AgentImpact {
	impact := AgentImpact{
		Total: len(agents),
	}
	for i := range agents {
		ag := &agents[i]
		if ag.Phase == string(state.PhaseRunning) {
			impact.Running++
		}
		if agentMatchesRemote(ag, oldNorm) {
			impact.MatchingOldRemote++
		}
	}
	if reconcile {
		impact.Reconciled = impact.MatchingOldRemote
		impact.Stale = 0
	} else {
		impact.Reconciled = 0
		impact.Stale = impact.MatchingOldRemote
	}
	return impact
}

func agentMatchesRemote(ag *store.Agent, oldNorm string) bool {
	if ag == nil || ag.AppliedConfig == nil || ag.AppliedConfig.GitClone == nil {
		return false
	}
	u := strings.TrimSpace(ag.AppliedConfig.GitClone.URL)
	if u == "" {
		return false
	}
	return util.NormalizeGitRemote(u) == oldNorm
}

func listAllProjectAgents(ctx context.Context, st store.Store, projectID string) ([]store.Agent, error) {
	var all []store.Agent
	cursor := ""
	for {
		res, err := st.ListAgents(ctx, store.AgentFilter{ProjectID: projectID}, store.ListOptions{
			Limit:  500,
			Cursor: cursor,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, res.Items...)
		if res.NextCursor == "" || len(res.Items) == 0 {
			break
		}
		cursor = res.NextCursor
	}
	return all, nil
}

func existingDefaultBranch(project *store.Project) string {
	if project != nil && project.Labels != nil {
		if b := strings.TrimSpace(project.Labels[store.LabelDefaultBranch]); b != "" {
			return b
		}
	}
	return DefaultBranchFallback
}

func snapshotProjectRemote(project *store.Project, ghHost string) RemoteSnapshot {
	cloneURL := util.ResolveCloneURL(project.Labels[store.LabelCloneURL], project.GitRemote)
	sourceURL := ""
	if project.Labels != nil {
		sourceURL = project.Labels[store.LabelSourceURL]
	}
	if sourceURL == "" {
		sourceURL = util.SanitizeGitSourceURL(project.GitRemote)
	}
	provider := ""
	if repo, ok := ParseSCMRemote(project.GitRemote, ghHost); ok {
		provider = string(repo.Provider)
	}
	return RemoteSnapshot{
		GitRemote:     util.NormalizeGitRemote(project.GitRemote),
		CloneURL:      cloneURL,
		SourceURL:     sourceURL,
		DefaultBranch: existingDefaultBranch(project),
		Provider:      provider,
		Transport:     TransportForCloneURL(cloneURL),
	}
}

func (h *Handlers) emitAuditEvent(
	ctx context.Context,
	r *http.Request,
	projectID, oldRemote, newRemote, changeKind string,
	githubUnbound bool,
	githubInstallID *int64,
	reconciledAgents int64,
) {
	principal := auditevent.IdentityRef{Kind: auditevent.IdentitySystem, ID: "system"}
	if caller, ok := h.deps.CallerIdentity(ctx); ok && caller.UserID != "" {
		principal = auditevent.IdentityRef{Kind: auditevent.IdentityUser, ID: caller.UserID}
	}
	event, err := auditevent.BuildProjectGitRemoteUpdateEvent(ctx, auditevent.ProjectGitRemoteUpdateInput{
		ProjectID:             projectID,
		Principal:             principal,
		OldRemote:             oldRemote,
		NewRemote:             newRemote,
		ChangeKind:            changeKind,
		GitHubUnbound:         githubUnbound,
		GitHubInstallationID:  githubInstallID,
		ReconciledAgentsCount: reconciledAgents,
		Request: &auditevent.RequestRef{
			Method: r.Method,
			Route:  "/api/v1/projects/{id}/git-remote",
		},
	})
	if err != nil {
		return
	}
	h.deps.EmitAuditEvent(ctx, event)
}
