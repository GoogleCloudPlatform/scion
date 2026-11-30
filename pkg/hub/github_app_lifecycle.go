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
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// webhookInstallationEvent represents the payload for installation webhook events.
type webhookInstallationEvent struct {
	Action       string `json:"action"` // created, deleted, suspend, unsuspend
	Installation struct {
		ID      int64 `json:"id"`
		AppID   int64 `json:"app_id"`
		Account struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"account"`
		RepositorySelection string `json:"repository_selection"` // all, selected
	} `json:"installation"`
	Repositories []struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
		Name     string `json:"name"`
	} `json:"repositories"`
}

func (s *Server) processInstallationWebhook(ctx context.Context, body []byte) error {
	var event webhookInstallationEvent
	if err := json.Unmarshal(body, &event); err != nil {
		return err
	}

	installationID := event.Installation.ID

	switch event.Action {
	case "created":
		// Record the installation and match to projects
		repos := make([]string, len(event.Repositories))
		for i, r := range event.Repositories {
			repos[i] = r.FullName
		}

		installation := &store.GitHubInstallation{
			InstallationID: installationID,
			AccountLogin:   event.Installation.Account.Login,
			AccountType:    event.Installation.Account.Type,
			AppID:          event.Installation.AppID,
			Repositories:   repos,
			Status:         store.GitHubInstallationStatusActive,
		}

		if err := s.store.CreateGitHubInstallation(ctx, installation); err != nil {
			// Idempotent — if already exists, just log and continue
			slog.Info("Installation already exists (idempotent)", "installation_id", installationID)
		}

		// Auto-match projects by repo
		s.matchProjectsToInstallation(ctx, installation)

	case "deleted":
		// Mark installation as deleted, update affected projects
		existing, err := s.store.GetGitHubInstallation(ctx, installationID)
		if err != nil {
			slog.Warn("Installation not found for deletion webhook", "installation_id", installationID)
			return nil
		}

		existing.Status = store.GitHubInstallationStatusDeleted
		if err := s.store.UpdateGitHubInstallation(ctx, existing); err != nil {
			slog.Error("Failed to update installation status", "error", err)
		}

		// Set affected projects to error state
		s.updateProjectsForInstallation(ctx, installationID, store.GitHubAppStateError,
			githubapp.ErrCodeInstallationRevoked, "Installation was revoked on GitHub. Reinstall the GitHub App for this org/account.")

	case "suspend":
		existing, err := s.store.GetGitHubInstallation(ctx, installationID)
		if err != nil {
			slog.Warn("Installation not found for suspend webhook", "installation_id", installationID)
			return nil
		}

		existing.Status = store.GitHubInstallationStatusSuspended
		if err := s.store.UpdateGitHubInstallation(ctx, existing); err != nil {
			slog.Error("Failed to update installation status", "error", err)
		}

		s.updateProjectsForInstallation(ctx, installationID, store.GitHubAppStateError,
			githubapp.ErrCodeInstallationSuspended, "Installation is suspended. Contact org admin to unsuspend.")

	case "unsuspend":
		existing, err := s.store.GetGitHubInstallation(ctx, installationID)
		if err != nil {
			slog.Warn("Installation not found for unsuspend webhook", "installation_id", installationID)
			return nil
		}

		existing.Status = store.GitHubInstallationStatusActive
		if err := s.store.UpdateGitHubInstallation(ctx, existing); err != nil {
			slog.Error("Failed to update installation status", "error", err)
		}

		// Clear error state — will be validated on next token mint
		s.updateProjectsForInstallation(ctx, installationID, store.GitHubAppStateUnchecked, "", "")

	case "new_permissions_accepted":
		if s.githubTriggersEnabled() {
			// Refresh cached App identity (events + permissions) and reset
			// degraded/permission_denied projects on this installation back to
			// unchecked so the next mint validates the newly accepted permissions
			// (§10.3, §11 G12).
			if _, err := s.refreshGitHubAppIdentity(ctx); err != nil {
				slog.Warn("Failed to refresh GitHub App identity after new_permissions_accepted",
					"installation_id", installationID, "error", upstreamText(err.Error()))
			}
			s.resetPermissionDeniedProjectsForInstallation(ctx, installationID)
		}
	}

	return nil
}

// webhookInstallationRepositoriesEvent represents the payload for installation_repositories events.
type webhookInstallationRepositoriesEvent struct {
	Action       string `json:"action"` // added, removed
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	RepositoriesAdded []struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
		Name     string `json:"name"`
	} `json:"repositories_added"`
	RepositoriesRemoved []struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
		Name     string `json:"name"`
	} `json:"repositories_removed"`
	RepositorySelection string `json:"repository_selection"`
}

func (s *Server) processInstallationRepositoriesWebhook(ctx context.Context, body []byte) error {
	var event webhookInstallationRepositoriesEvent
	if err := json.Unmarshal(body, &event); err != nil {
		return err
	}

	installationID := event.Installation.ID

	existing, err := s.store.GetGitHubInstallation(ctx, installationID)
	if err != nil {
		slog.Warn("Installation not found for repos webhook", "installation_id", installationID)
		return nil
	}

	switch event.Action {
	case "added":
		// Add new repos to the installation's repo list
		addedFullNames := make([]string, 0, len(event.RepositoriesAdded))
		for _, repo := range event.RepositoriesAdded {
			addedFullNames = append(addedFullNames, repo.FullName)
			found := false
			for _, existing := range existing.Repositories {
				if existing == repo.FullName {
					found = true
					break
				}
			}
			if !found {
				existing.Repositories = append(existing.Repositories, repo.FullName)
			}
		}
		if err := s.store.UpdateGitHubInstallation(ctx, existing); err != nil {
			slog.Error("Failed to update installation repos", "error", err)
		}

		// Clear removed flag on any extra repos that were re-added.
		s.clearExtraReposForAddedRepos(ctx, installationID, addedFullNames)

		// Check if any existing projects now match newly added repos
		s.matchProjectsToInstallation(ctx, existing)

	case "removed":
		// Remove repos from the installation's repo list. GitHub owner and
		// repo names are case-insensitive, so the set is keyed by the
		// lowercased owner/repo.
		removedSet := make(map[string]bool)
		for _, repo := range event.RepositoriesRemoved {
			removedSet[strings.ToLower(repo.FullName)] = true
		}

		filtered := existing.Repositories[:0]
		for _, r := range existing.Repositories {
			if !removedSet[strings.ToLower(r)] {
				filtered = append(filtered, r)
			}
		}
		existing.Repositories = filtered
		if err := s.store.UpdateGitHubInstallation(ctx, existing); err != nil {
			slog.Error("Failed to update installation repos", "error", err)
		}

		// Check if any projects using this installation lost their repo
		s.checkProjectsForRemovedRepos(ctx, installationID, removedSet)
	}

	return nil
}

// matchProjectsToInstallation finds projects whose git remote matches repos in the
// installation and auto-associates them. Returns the list of matched project IDs.
func (s *Server) matchProjectsToInstallation(ctx context.Context, installation *store.GitHubInstallation) []string {
	if len(installation.Repositories) == 0 {
		return nil
	}

	// Build a set of normalized repo full names (owner/repo) from the installation
	repoSet := make(map[string]bool, len(installation.Repositories))
	for _, r := range installation.Repositories {
		repoSet[strings.ToLower(r)] = true
	}

	// Page through all projects and check their git remote against the installation repos
	var matched []string
	if err := s.forEachGitHubAppProject(ctx, func(project *store.Project) {
		if project.GitRemote == "" {
			return
		}

		// Extract owner/repo from the git remote URL; a remote on any host
		// other than the configured GitHub host yields "".
		ownerRepo := s.githubOwnerRepo(project.GitRemote)
		if ownerRepo == "" {
			return
		}

		if !repoSet[strings.ToLower(ownerRepo)] {
			return
		}

		// Only auto-associate if the project doesn't already have an installation
		if project.GitHubInstallationID != nil {
			return
		}

		// A repo-name match only selects the candidate: associate only an
		// authorized association (host, installation account, and the
		// creator's own GitHub access; see authorizeGitHubAppAssociation).
		if _, authzErr := s.authorizeGitHubAppAssociation(ctx, project, installation.InstallationID); authzErr != nil {
			slog.Info("Not auto-associating project with GitHub App installation: association not authorized",
				"project_id", project.ID, "installation_id", installation.InstallationID, "error", authzErr)
			return
		}

		// Associate the project with this installation
		s.setGitHubInstallationAssociation(project, installation.InstallationID)

		if err := s.store.UpdateProject(ctx, project); err != nil {
			slog.Error("Failed to associate project with installation",
				"project_id", project.ID, "installation_id", installation.InstallationID, "error", err)
			return
		}
		s.invalidateGitHubAssociation(project.ID)
		s.events.PublishProjectUpdated(ctx, project)

		slog.Info("Auto-associated project with GitHub App installation",
			"project_id", project.ID, "project_name", project.Name,
			"installation_id", installation.InstallationID, "account", installation.AccountLogin)
		matched = append(matched, project.ID)
	}); err != nil {
		slog.Error("Failed to list projects for matching", "error", err)
	}

	return matched
}

// updateProjectsForInstallation updates the GitHub App status for all projects
// associated with the given installation.
func (s *Server) updateProjectsForInstallation(ctx context.Context, installationID int64, state, errorCode, errorMessage string) {
	now := timeNow()
	if err := s.forEachGitHubAppProject(ctx, func(project *store.Project) {
		if project.GitHubInstallationID == nil || *project.GitHubInstallationID != installationID {
			return
		}

		// Preserve the existing LastTokenMint before overwriting
		var lastTokenMint *time.Time
		if project.GitHubAppStatus != nil {
			lastTokenMint = project.GitHubAppStatus.LastTokenMint
		}

		project.GitHubAppStatus = &store.GitHubAppProjectStatus{
			State:         state,
			ErrorCode:     errorCode,
			ErrorMessage:  errorMessage,
			LastChecked:   now,
			LastTokenMint: lastTokenMint,
		}
		if state == store.GitHubAppStateError {
			project.GitHubAppStatus.LastError = &now
		}

		if err := s.store.UpdateProjectGitHubAppStatus(ctx, project.ID, project.GitHubAppStatus); err != nil {
			slog.ErrorContext(ctx, "Failed to update project GitHub App status",
				"project_id", project.ID, "error", err)
		} else if s.events != nil {
			s.events.PublishProjectUpdated(ctx, project)
		}
	}); err != nil {
		slog.Error("Failed to list projects for status update", "error", err)
	}
}

// resetPermissionDeniedProjectsPageSize is the ListProjects page size used by
// resetPermissionDeniedProjectsForInstallation (a variable so tests can force
// multi-page traversal without inserting thousands of rows).
var resetPermissionDeniedProjectsPageSize = githubAssociationReportPageSize

// resetPermissionDeniedProjectsForInstallation clears degraded or
// permission_denied GitHubAppStatus back to unchecked for projects associated
// with installationID (§10.3). Other error states (for example suspended or
// repo_not_accessible) and active projects are left untouched.
func (s *Server) resetPermissionDeniedProjectsForInstallation(ctx context.Context, installationID int64) {
	pageSize := resetPermissionDeniedProjectsPageSize
	if pageSize <= 0 {
		pageSize = githubAssociationReportPageSize
	}

	now := timeNow()
	cursor := ""
	for {
		page, err := s.store.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{
			Limit:          pageSize,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			slog.Error("Failed to list projects for permission acceptance reset", "error", err)
			return
		}

		for i := range page.Items {
			project := &page.Items[i]
			if project.GitHubInstallationID == nil || *project.GitHubInstallationID != installationID {
				continue
			}
			if project.GitHubAppStatus == nil {
				continue
			}
			if project.GitHubAppStatus.State != store.GitHubAppStateDegraded &&
				project.GitHubAppStatus.ErrorCode != githubapp.ErrCodePermissionDenied {
				continue
			}

			lastTokenMint := project.GitHubAppStatus.LastTokenMint
			project.GitHubAppStatus = &store.GitHubAppProjectStatus{
				State:         store.GitHubAppStateUnchecked,
				LastChecked:   now,
				LastTokenMint: lastTokenMint,
			}

			if err := s.store.UpdateProjectGitHubAppStatus(ctx, project.ID, project.GitHubAppStatus); err != nil {
				slog.ErrorContext(ctx, "Failed to reset project GitHub App status after new_permissions_accepted",
					"project_id", project.ID, "error", err)
				continue
			}
			s.invalidateGitHubAssociation(project.ID)
			if s.events != nil {
				s.events.PublishProjectUpdated(ctx, project)
			}
		}

		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
}

// checkProjectsForRemovedRepos checks if any projects using the given installation
// have lost access to their repository. removedRepos is keyed by lowercased
// owner/repo. For each affected project, it marks GitHubAppStatus as
// repo_not_accessible and pauses its GitHub-sourced triggers with
// status_reason = source_deleted (§10.3). Installation trigger_routing entries
// are intentionally left untouched so they surface as stale_primary (§8.4).
func (s *Server) checkProjectsForRemovedRepos(ctx context.Context, installationID int64, removedRepos map[string]bool) {
	if len(removedRepos) == 0 {
		return
	}

	now := timeNow()
	if err := s.forEachGitHubAppProject(ctx, func(project *store.Project) {
		if project.GitHubInstallationID == nil || *project.GitHubInstallationID != installationID {
			return
		}

		s.flagExtraReposForRemovedRepos(ctx, project, installationID, removedRepos)

		if project.GitRemote == "" {
			return
		}

		ownerRepo := s.githubOwnerRepo(project.GitRemote)
		if ownerRepo == "" || !removedRepos[strings.ToLower(ownerRepo)] {
			return
		}

		project.GitHubAppStatus = &store.GitHubAppProjectStatus{
			State:        store.GitHubAppStateError,
			ErrorCode:    githubapp.ErrCodeRepoNotAccessible,
			ErrorMessage: "Target repo was removed from the GitHub App installation. Add the repo back to the installation on GitHub.",
			LastChecked:  now,
			LastError:    &now,
		}

		if err := s.store.UpdateProjectGitHubAppStatus(ctx, project.ID, project.GitHubAppStatus); err != nil {
			slog.ErrorContext(ctx, "Failed to update project after repo removal",
				"project_id", project.ID, "error", err)
		} else {
			s.invalidateGitHubAssociation(project.ID)
			if s.events != nil {
				s.events.PublishProjectUpdated(ctx, project)
			}
		}

		s.pauseGitHubTriggersForRemovedRepo(ctx, project, installationID, ownerRepo)
	}); err != nil {
		slog.Error("Failed to list projects for repo removal check", "error", err)
	}
}

// pauseGitHubTriggersForRemovedRepo releases the project's active GitHub
// trigger subject claims with release_reason = association_lost, pauses every
// active (or reason-less paused) GitHub-sourced trigger in project with
// status_reason = source_deleted, and writes a mutation audit record for each
// paused trigger (§10.3). Triggers already paused with a system reason
// (including source_deleted on redelivery) are skipped so the operation is
// idempotent.
func (s *Server) pauseGitHubTriggersForRemovedRepo(ctx context.Context, project *store.Project, installationID int64, ownerRepo string) {
	if project == nil || project.ID == "" {
		return
	}

	// Release this project's active GitHub trigger subject claims with
	// release_reason = "association_lost" (§10.3).
	if releasedClaims, err := s.store.ReleaseTriggerSubjectClaimsForProjectBySourceKind(
		ctx,
		project.ID,
		store.TriggerSourceKindGitHub,
		store.TriggerSubjectClaimReleaseReasonAssociationLost,
		timeNow().UTC(),
	); err != nil {
		slog.WarnContext(ctx, "Failed to release GitHub trigger subject claims after repo removal",
			"project_id", project.ID, "installation_id", installationID, "error", err)
	} else if releasedClaims > 0 {
		m := serverTriggerMetrics{srv: s}
		m.RecordSubjectClaim(SubjectClaimStateActive, -int64(releasedClaims))
		m.RecordSubjectClaim(SubjectClaimStateReleased, int64(releasedClaims))
		slog.InfoContext(ctx, "Released GitHub trigger subject claims after repository removal from installation",
			"project_id", project.ID,
			"installation_id", installationID,
			"repo", strings.ToLower(strings.TrimSpace(ownerRepo)),
			"released", releasedClaims,
			"release_reason", store.TriggerSubjectClaimReleaseReasonAssociationLost,
		)
	}

	var matches []store.Trigger
	opts := store.ListOptions{Limit: scheduleCreatorPausePageSize, SkipTotalCount: true}
	for {
		page, err := s.store.ListTriggers(ctx, store.TriggerFilter{
			ProjectID:  project.ID,
			SourceKind: store.TriggerSourceKindGitHub,
		}, opts)
		if err != nil {
			slog.Warn("Failed to list GitHub triggers after repo removal",
				"project_id", project.ID, "installation_id", installationID, "error", err)
			return
		}
		for _, tr := range page.Items {
			if tr.Status == store.TriggerStatusActive ||
				(tr.Status == store.TriggerStatusPaused && tr.StatusReason == store.TriggerStatusReasonNone) {
				matches = append(matches, tr)
			}
		}
		if page.NextCursor == "" || page.NextCursor == opts.Cursor {
			break
		}
		opts.Cursor = page.NextCursor
	}

	lowerRepo := strings.ToLower(strings.TrimSpace(ownerRepo))
	paused := 0
	for i, tr := range matches {
		if err := ctx.Err(); err != nil {
			slog.Warn("Stopped pausing GitHub triggers after repo removal: context done",
				"project_id", project.ID, "unpaused", len(matches)-i, "error", err)
			break
		}

		audit := newTriggerAudit(ctx, mutationTypeTriggerPause, tr.ID)
		afterBytes, _ := json.Marshal(map[string]any{
			"project_id":      project.ID,
			"trigger_id":      tr.ID,
			"name":            tr.Name,
			"status":          store.TriggerStatusPaused,
			"status_reason":   store.TriggerStatusReasonSourceDeleted,
			"installation_id": installationID,
			"repo":            lowerRepo,
			"cause":           "installation_repositories.removed",
		})
		audit.AfterSummary = string(afterBytes)

		err := s.store.WithTx(ctx, func(tx store.Store) error {
			if pErr := s.pauseTriggerWithReason(ctx, tx, tr, store.TriggerStatusReasonSourceDeleted); pErr != nil {
				return pErr
			}
			return tx.CreateMutationAudit(ctx, audit)
		})
		switch {
		case err == nil:
			paused++
		case errors.Is(err, store.ErrRevisionConflict), errors.Is(err, store.ErrNotFound):
			// Edited, resumed, or deleted since it was listed.
		default:
			slog.Warn("Failed to pause GitHub trigger after repo removal",
				"project_id", project.ID, "trigger_id", tr.ID, "error", err)
		}
	}
	if paused > 0 {
		slog.Info("Paused GitHub triggers after repository removal from installation",
			"project_id", project.ID,
			"installation_id", installationID,
			"repo", lowerRepo,
			"paused", paused,
			"status_reason", store.TriggerStatusReasonSourceDeleted,
		)
	}
}
