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
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const maxLoggedSetupActionRunes = 32

func truncateSetupAction(action string) string {
	if len(action) <= maxLoggedSetupActionRunes {
		return action
	}
	runes := []rune(action)
	if len(runes) <= maxLoggedSetupActionRunes {
		return action
	}
	return string(runes[:maxLoggedSetupActionRunes])
}

// handleGitHubAppSetup handles GET /github-app/setup.
// This is the post-installation callback URL configured on the GitHub App.
// GitHub redirects here after a user installs or configures the app.
func (s *Server) handleGitHubAppSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	if s.githubAppSetupRateLimiter != nil {
		if allowed, retryAfter := s.githubAppSetupRateLimiter.Allow(r); !allowed {
			if retryAfter < 1 {
				retryAfter = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeError(w, http.StatusTooManyRequests, ErrCodeRateLimited, "too many setup callbacks", nil)
			return
		}
	}

	installationIDStr := r.URL.Query().Get("installation_id")
	setupAction := r.URL.Query().Get("setup_action")

	if installationIDStr == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "missing installation_id parameter", nil)
		return
	}

	installationID, err := strconv.ParseInt(installationIDStr, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "invalid installation_id", nil)
		return
	}

	ctx := r.Context()

	slog.Info("GitHub App setup callback",
		"installation_id", installationID,
		"setup_action", truncateSetupAction(setupAction),
	)

	// Get the GitHub App client to look up installation details
	client, err := s.getGitHubAppClient()
	if err != nil {
		slog.Error("GitHub App not configured", "error", err)
		writeError(w, http.StatusServiceUnavailable, ErrCodeInternalError, "GitHub App not configured", nil)
		return
	}

	// Fetch installation details from GitHub
	ghInstallation, err := client.GetInstallation(ctx, installationID)
	if err != nil {
		slog.Error("Failed to fetch installation from GitHub", "error", err, "installation_id", installationID)
		writeError(w, http.StatusBadGateway, ErrCodeInternalError, "failed to fetch installation details from GitHub", nil)
		return
	}

	// List repos for this installation
	repos, repoErr := client.ListInstallationRepos(ctx, installationID)
	if repoErr != nil {
		slog.Warn("Failed to list installation repos", "error", upstreamText(repoErr.Error()), "installation_id", installationID)
		// Continue without repos — we can still record the installation
	}

	repoNames := make([]string, len(repos))
	for i, repo := range repos {
		repoNames[i] = repo.FullName
	}

	// Record the installation (create if missing, update if already present).
	// CreateGitHubInstallation uses ON CONFLICT DO NOTHING and returns nil on
	// an existing row, so check explicitly rather than relying on a create error.
	installation := &store.GitHubInstallation{
		InstallationID: installationID,
		AccountLogin:   ghInstallation.Account.Login,
		AccountType:    ghInstallation.Account.Type,
		AppID:          ghInstallation.AppID,
		Repositories:   repoNames,
		Status:         store.GitHubInstallationStatusActive,
	}

	if ghInstallation.SuspendedAt != nil {
		installation.Status = store.GitHubInstallationStatusSuspended
	}

	existing, getErr := s.store.GetGitHubInstallation(ctx, installationID)
	switch {
	case getErr == nil:
		existing.AccountLogin = installation.AccountLogin
		existing.AccountType = installation.AccountType
		if repoErr == nil {
			existing.Repositories = installation.Repositories
		}
		existing.Status = installation.Status
		if updateErr := s.store.UpdateGitHubInstallation(ctx, existing); updateErr != nil {
			slog.Error("Failed to update existing installation", "installation_id", installationID, "error", updateErr)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to save GitHub App installation", nil)
			return
		}
		installation = existing
	case errors.Is(getErr, store.ErrNotFound):
		if createErr := s.store.CreateGitHubInstallation(ctx, installation); createErr != nil {
			slog.Error("Failed to create installation", "installation_id", installationID, "error", createErr)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to save GitHub App installation", nil)
			return
		}
	default:
		slog.Error("Failed to load existing installation", "installation_id", installationID, "error", getErr)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "failed to save GitHub App installation", nil)
		return
	}

	// Auto-match projects
	matchedProjects := s.matchProjectsToInstallation(ctx, installation)

	// Redirect to the GitHub App setup page so the user can see their projects
	// and configure installations. Pass the installation ID and matched project
	// count for context.
	redirectURL := fmt.Sprintf("/github-app/installed?installation_id=%d&matched=%d", installationID, len(matchedProjects))
	http.Redirect(w, r, redirectURL, http.StatusFound)
}

// handleGitHubAppDiscover handles POST /api/v1/github-app/installations/discover.
// It queries the GitHub API for all installations and syncs them to the store,
// then auto-matches installations to projects.
func (s *Server) handleGitHubAppDiscover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()

	client, err := s.getGitHubAppClient()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeInternalError, "GitHub App not configured", nil)
		return
	}

	// List all installations from GitHub
	ghInstallations, err := client.ListInstallations(ctx)
	if err != nil {
		slog.Warn("Failed to list GitHub App installations", "error", upstreamText(err.Error()))
		writeError(w, http.StatusBadGateway, ErrCodeInternalError,
			"failed to list installations from GitHub", nil)
		return
	}

	var discovered []map[string]interface{}
	var failedCount int
	for _, ghInst := range ghInstallations {
		status := store.GitHubInstallationStatusActive
		if ghInst.SuspendedAt != nil {
			status = store.GitHubInstallationStatusSuspended
		}

		// Try to list repos for each installation
		repos, listErr := client.ListInstallationRepos(ctx, ghInst.ID)
		if listErr != nil {
			failedCount++
			slog.Warn("Failed to list repos for installation", "installation_id", ghInst.ID, "error", upstreamText(listErr.Error()))

			// Preserve the last known repository list for existing installations.
			var preservedRepos []string
			existing, getErr := s.store.GetGitHubInstallation(ctx, ghInst.ID)
			if getErr == nil {
				preservedRepos = existing.Repositories
				existing.AccountLogin = ghInst.Account.Login
				existing.AccountType = ghInst.Account.Type
				existing.Status = status
				if updateErr := s.store.UpdateGitHubInstallation(ctx, existing); updateErr != nil {
					slog.Error("Failed to update existing installation metadata", "installation_id", ghInst.ID, "error", updateErr)
				}
			} else if errors.Is(getErr, store.ErrNotFound) {
				installation := &store.GitHubInstallation{
					InstallationID: ghInst.ID,
					AccountLogin:   ghInst.Account.Login,
					AccountType:    ghInst.Account.Type,
					AppID:          ghInst.AppID,
					Repositories:   []string{},
					Status:         status,
				}
				if createErr := s.store.CreateGitHubInstallation(ctx, installation); createErr != nil {
					slog.Error("Failed to create installation", "installation_id", ghInst.ID, "error", createErr)
				}
			} else {
				slog.Error("Failed to load existing installation", "installation_id", ghInst.ID, "error", getErr)
			}

			if preservedRepos == nil {
				preservedRepos = []string{}
			}
			discovered = append(discovered, map[string]interface{}{
				"installation_id":  ghInst.ID,
				"account":          ghInst.Account.Login,
				"repositories":     preservedRepos,
				"matched_projects": []string(nil),
				"error":            "failed to list repositories from GitHub",
			})
			continue
		}

		repoNames := make([]string, len(repos))
		for i, repo := range repos {
			repoNames[i] = repo.FullName
		}

		installation := &store.GitHubInstallation{
			InstallationID: ghInst.ID,
			AccountLogin:   ghInst.Account.Login,
			AccountType:    ghInst.Account.Type,
			AppID:          ghInst.AppID,
			Repositories:   repoNames,
			Status:         status,
		}

		existing, getErr := s.store.GetGitHubInstallation(ctx, ghInst.ID)
		if getErr == nil {
			existing.AccountLogin = ghInst.Account.Login
			existing.AccountType = ghInst.Account.Type
			existing.Repositories = repoNames
			existing.Status = status
			if updateErr := s.store.UpdateGitHubInstallation(ctx, existing); updateErr != nil {
				slog.Error("Failed to update existing installation", "installation_id", ghInst.ID, "error", updateErr)
			}
		} else if errors.Is(getErr, store.ErrNotFound) {
			if createErr := s.store.CreateGitHubInstallation(ctx, installation); createErr != nil {
				slog.Error("Failed to create installation", "installation_id", ghInst.ID, "error", createErr)
			}
		} else {
			slog.Error("Failed to load existing installation", "installation_id", ghInst.ID, "error", getErr)
		}

		matchedProjects := s.matchProjectsToInstallation(ctx, installation)

		discovered = append(discovered, map[string]interface{}{
			"installation_id":  ghInst.ID,
			"account":          ghInst.Account.Login,
			"repositories":     repoNames,
			"matched_projects": matchedProjects,
		})
	}

	if failedCount > 0 {
		writeError(w, http.StatusBadGateway, ErrCodeInternalError,
			fmt.Sprintf("failed to list repositories for %d of %d GitHub App installation(s)", failedCount, len(ghInstallations)),
			map[string]interface{}{
				"installations": discovered,
				"total":         len(discovered),
				"failed":        failedCount,
			})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"installations": discovered,
		"total":         len(discovered),
	})
}

// forEachGitHubAppProject pages through every project in the store via
// ListProjects cursor pagination and calls visit on each project. The store
// caps a single ListProjects page at 1000 rows, so callers must follow
// NextCursor until exhausted rather than relying on a single large Limit.
func (s *Server) forEachGitHubAppProject(ctx context.Context, visit func(project *store.Project)) error {
	cursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := s.store.ListProjects(ctx, store.ProjectFilter{}, store.ListOptions{
			Limit:          githubAssociationReportPageSize,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if err != nil {
			return err
		}
		if page == nil {
			break
		}
		for i := range page.Items {
			visit(&page.Items[i])
		}
		if page.NextCursor == "" || page.NextCursor == cursor || len(page.Items) == 0 {
			break
		}
		cursor = page.NextCursor
	}
	return nil
}

// requireGitHubInstallationHasRepo checks that project's repository is still
// present (case-insensitively) in its GitHub App installation's repository
// list, enforcing §10.3 ("un-paused after re-association") when resuming a
// source_deleted GitHub trigger.
func (s *Server) requireGitHubInstallationHasRepo(w http.ResponseWriter, r *http.Request, project *store.Project) bool {
	if project == nil || project.GitHubInstallationID == nil || *project.GitHubInstallationID <= 0 {
		writeError(w, http.StatusConflict, ErrCodeGitHubNotAssociated,
			"project does not have a GitHub App installation", nil)
		return false
	}
	ownerRepo := s.githubOwnerRepo(project.GitRemote)
	if ownerRepo == "" {
		writeError(w, http.StatusConflict, ErrCodeGitHubNotAssociated,
			"project does not have a GitHub repository remote", nil)
		return false
	}
	inst, err := s.store.GetGitHubInstallation(r.Context(), *project.GitHubInstallationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusConflict, ErrCodeGitHubNotAssociated,
				"project's GitHub App installation was not found", nil)
			return false
		}
		slog.ErrorContext(r.Context(), "Failed to load GitHub installation for trigger resume",
			"project_id", project.ID, "installation_id", *project.GitHubInstallationID, "error", err)
		InternalError(w)
		return false
	}
	for _, repo := range inst.Repositories {
		if strings.EqualFold(repo, ownerRepo) {
			return true
		}
	}
	writeError(w, http.StatusConflict, githubapp.ErrCodeRepoNotAccessible,
		"project repository is not in the GitHub App installation's repository list; re-add the repository to the installation (or discover/sync installations) before resuming this trigger", nil)
	return false
}
