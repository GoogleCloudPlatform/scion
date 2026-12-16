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
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/dryrun"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// getGitHubAppClient creates a GitHub App client from the server's configuration.
// It resolves the private key from: 1) in-memory config, 2) private key file path,
// 3) secrets backend (hub-scoped GITHUB_APP_PRIVATE_KEY secret).
func (s *Server) getGitHubAppClient() (*githubapp.Client, error) {
	s.mu.RLock()
	cfg := s.config.GitHubAppConfig
	s.mu.RUnlock()

	if cfg.AppID == 0 {
		return nil, fmt.Errorf("github app not configured: missing app_id")
	}

	var keyData []byte
	var keySource string
	var err error

	if cfg.PrivateKey != "" {
		keyData = []byte(cfg.PrivateKey)
		keySource = "in-memory config"
		s.warnGitHubAppKeyOverride(context.Background())
	} else if cfg.PrivateKeyPath != "" {
		keyData, err = os.ReadFile(cfg.PrivateKeyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read private key file %q: %w", cfg.PrivateKeyPath, err)
		}
		keySource = "file:" + cfg.PrivateKeyPath
		s.warnGitHubAppKeyOverride(context.Background())
	} else {
		// Try loading from secrets backend
		keyStr, secretErr := s.loadGitHubAppSecret(context.Background(), GitHubAppSecretPrivateKey)
		if secretErr != nil || keyStr == "" {
			return nil, fmt.Errorf("github app not configured: no private key found (checked in-memory config, file path, and secrets backend)")
		}
		keyData = []byte(keyStr)
		keySource = "secrets backend"
	}

	slog.Debug("Loading GitHub App private key", "app_id", cfg.AppID, "key_source", keySource, "key_bytes", len(keyData))

	return githubapp.NewClient(githubapp.Config{
		AppID:      cfg.AppID,
		PrivateKey: string(keyData),
		APIBaseURL: cfg.APIBaseURL,
	}, keyData)
}

// mintGitHubAppToken mints a fresh GitHub App installation token for a project
// (agent delivery/refresh, status check, resource import, skills). It is
// intentionally uncached so agent tokens retain their full lifetime and
// status checks always contact GitHub.
func (s *Server) mintGitHubAppToken(ctx context.Context, project *store.Project) (string, string, error) {
	tok, exp, _, err := s.mintGitHubAppTokenInternal(ctx, project, nil, false, nil, false)
	return tok, exp, err
}

// MintGitHubAppTokenWithPermissions mints (or returns a cached) repository-scoped
// GitHub App installation token for hub-internal Stage 3 callers (trigger
// enrichment and github.comment) with an explicit permission set (§7.3).
// Association authorization runs on every call; if requested contains any
// "write" permission level under a read-only grant (such as a pull-only creator
// proof), it refuses with ErrGitHubWriteNotPermitted rather than downgrading.
func (s *Server) MintGitHubAppTokenWithPermissions(
	ctx context.Context,
	project *store.Project,
	requested githubapp.TokenPermissions,
) (string, string, error) {
	tok, exp, _, err := s.mintGitHubAppTokenInternal(ctx, project, &requested, true, nil, false)
	return tok, exp, err
}

// githubMintSeams bundles the store, event-publisher, and status-persistence
// dependencies for GitHub App token minting. Live mints receive the server's
// real store and publisher; dry-run previews receive a ReadOnlyStore and
// noopEventPublisher with persistStatus=false so status writes and bus
// publishes are structurally impossible (test-events-and-simulate-design §9).
type githubMintSeams struct {
	store         store.Store
	events        EventPublisher
	persistStatus bool
	dryRun        bool
}

func readOnlyGitHubMintSeams(s *Server) githubMintSeams {
	return githubMintSeams{
		store:         dryrun.NewReadOnlyStore(s.store),
		events:        noopEventPublisher{},
		persistStatus: false,
		dryRun:        true,
	}
}

func githubMintSeamsForServer(ctx context.Context, s *Server, extraRead bool) githubMintSeams {
	if isDryRunPreview(ctx) {
		return readOnlyGitHubMintSeams(s)
	}
	return githubMintSeams{
		store:         s.store,
		events:        s.events,
		persistStatus: !extraRead,
		dryRun:        false,
	}
}

func updateProjectGitHubAppStatusWithSeams(ctx context.Context, seams githubMintSeams, project *store.Project, state, errorCode, errorMessage string) {
	if !seams.persistStatus || seams.dryRun {
		return
	}
	now := timeNow()
	project.GitHubAppStatus = &store.GitHubAppProjectStatus{
		State:        state,
		ErrorCode:    errorCode,
		ErrorMessage: errorMessage,
		LastChecked:  now,
		LastError:    &now,
	}
	if err := seams.store.UpdateProjectGitHubAppStatus(ctx, project.ID, project.GitHubAppStatus); err != nil {
		slog.WarnContext(ctx, "Failed to update project GitHub App status", "project_id", project.ID, "error", err)
	} else if seams.events != nil {
		seams.events.PublishProjectUpdated(ctx, project)
	}
}

func (s *Server) mintGitHubAppTokenInternal(
	ctx context.Context,
	project *store.Project,
	requested *githubapp.TokenPermissions,
	useCache bool,
	overrideRepos []string,
	extraRead bool,
) (string, string, map[string]string, error) {
	return mintGitHubAppTokenWithSeams(ctx, s, project, requested, useCache, overrideRepos, extraRead, githubMintSeamsForServer(ctx, s, extraRead))
}

func mintGitHubAppTokenWithSeams(
	ctx context.Context,
	s *Server,
	project *store.Project,
	requested *githubapp.TokenPermissions,
	useCache bool,
	overrideRepos []string,
	extraRead bool,
	seams githubMintSeams,
) (string, string, map[string]string, error) {
	if project == nil || project.GitHubInstallationID == nil {
		return "", "", nil, fmt.Errorf("project has no GitHub App installation")
	}

	// Single choke for every token delivery leg (hub-host clone and pull,
	// agent env at create and refresh, the agent token-refresh endpoint,
	// extra-read minting, resource import, skills, the status check, trigger
	// enrichment and github.comment): the association must be authorized NOW,
	// whatever was recorded before. See github_app_association_authz.go. A
	// refusal, definitive or inconclusive, mints nothing and (for primary
	// mints) is surfaced on the project status.
	grant, authzErr := s.authorizeGitHubAppAssociation(ctx, project, *project.GitHubInstallationID)
	if authzErr != nil {
		errCode := githubAssociationErrorCode(authzErr)
		if seams.dryRun {
			slog.InfoContext(ctx, "GitHub App token refused: installation association not authorized",
				"dry_run", true, "project_id", project.ID, "error_code", errCode,
				"installation_id", *project.GitHubInstallationID, "error", authzErr)
		} else if s.githubAssociationRefusalLog.shouldLog(project.ID, *project.GitHubInstallationID, authzErr.Error()) {
			slog.WarnContext(ctx, "GitHub App token refused: installation association not authorized",
				"project_id", project.ID, "installation_id", *project.GitHubInstallationID, "error", authzErr)
		}
		updateProjectGitHubAppStatusWithSeams(ctx, seams, project, store.GitHubAppStateError,
			errCode, githubAppStatusMessage(errCode))
		return "", "", nil, authzErr
	}
	if !seams.dryRun {
		s.githubAssociationRefusalLog.clear(project.ID)
	}

	var perms githubapp.TokenPermissions
	if extraRead && requested != nil {
		// Extra-read mints pass an already App-grant-intersected read-only
		// permission set ({contents: read, metadata: read}).
		perms = *requested
	} else if requested != nil {
		var reqAppPerms map[string]string
		if !hasUsableStoredGitHubPermissions(project.GitHubPermissions) {
			id, hasID := s.GitHubAppIdentity(ctx)
			if !hasID || id == nil {
				const msg = "Unable to verify GitHub App permissions. See the hub log for details."
				if seams.dryRun {
					slog.InfoContext(ctx, "GitHub App token refused: app permissions unavailable",
						"dry_run", true, "project_id", project.ID, "error_code", githubapp.ErrCodeTokenMintFailed,
						"installation_id", *project.GitHubInstallationID)
				} else {
					slog.WarnContext(ctx, "GitHub App token refused: app permissions unavailable",
						"project_id", project.ID, "installation_id", *project.GitHubInstallationID)
				}
				updateProjectGitHubAppStatusWithSeams(ctx, seams, project, store.GitHubAppStateError,
					githubapp.ErrCodeTokenMintFailed, msg)
				return "", "", nil, &githubapp.TokenMintError{
					ErrorCode: githubapp.ErrCodeTokenMintFailed,
					Message:   msg,
				}
			}
			reqAppPerms = id.Permissions
		}
		var permErr error
		perms, permErr = scopeRequestedGitHubTokenPermissions(*requested, project.GitHubPermissions, grant, reqAppPerms)
		if permErr != nil {
			return "", "", nil, permErr
		}
	} else if hasUsableStoredGitHubPermissions(project.GitHubPermissions) {
		// Explicit stored project permissions are requested unchanged (still
		// capped by the association's proof).
		var ok bool
		perms, _, ok = effectiveGitHubTokenPermissions(project, grant, nil)
		if !ok {
			// The stored permissions scope to nothing under this proof:
			// workflows has no read level, so a read-only association drops
			// it, and a set naming only workflows leaves nothing to request.
			// Refuse here, before loading the App key, rather than falling
			// back to the defaults (more than was stored).
			const msg = "The project's GitHub token permissions request only workflows, which has no read level, and its installation association is read-only. Add another permission, or ask a hub admin to bind the installation."
			if seams.dryRun {
				slog.InfoContext(ctx, "GitHub App token refused: stored permissions empty under read-only association",
					"dry_run", true, "project_id", project.ID, "error_code", githubapp.ErrCodePermissionDenied,
					"installation_id", *project.GitHubInstallationID, "basis", grant.Basis)
			} else {
				slog.WarnContext(ctx, "GitHub App token refused: stored permissions empty under read-only association",
					"project_id", project.ID, "installation_id", *project.GitHubInstallationID, "basis", grant.Basis)
			}
			updateProjectGitHubAppStatusWithSeams(ctx, seams, project, store.GitHubAppStateDegraded,
				githubapp.ErrCodePermissionDenied, msg)
			return "", "", nil, &githubapp.TokenMintError{
				ErrorCode: githubapp.ErrCodePermissionDenied,
				Message:   msg,
			}
		}
	} else {
		// No usable stored permissions: intersect DefaultTokenPermissions with
		// the permissions actually granted to the GitHub App so read-only and
		// git-only Apps can mint scoped tokens without exceeding their grant.
		// Fail closed and visibly if the App's permissions are unavailable or
		// have no overlap with the defaults.
		id, hasID := s.GitHubAppIdentity(ctx)
		if !hasID || id == nil {
			const msg = "Unable to verify GitHub App permissions. See the hub log for details."
			if seams.dryRun {
				slog.InfoContext(ctx, "GitHub App token refused: app permissions unavailable",
					"dry_run", true, "project_id", project.ID, "error_code", githubapp.ErrCodeTokenMintFailed,
					"installation_id", *project.GitHubInstallationID)
			} else {
				slog.WarnContext(ctx, "GitHub App token refused: app permissions unavailable",
					"project_id", project.ID, "installation_id", *project.GitHubInstallationID)
			}
			updateProjectGitHubAppStatusWithSeams(ctx, seams, project, store.GitHubAppStateError,
				githubapp.ErrCodeTokenMintFailed, msg)
			return "", "", nil, &githubapp.TokenMintError{
				ErrorCode: githubapp.ErrCodeTokenMintFailed,
				Message:   msg,
			}
		}
		var ok bool
		perms, _, ok = effectiveGitHubTokenPermissions(project, grant, id.Permissions)
		if !ok {
			const msg = "GitHub App does not have any of the default permissions required for this project. Update the GitHub App's permissions or configure project token permissions."
			if seams.dryRun {
				slog.InfoContext(ctx, "GitHub App token refused: default permissions intersection with app grant is empty",
					"dry_run", true, "project_id", project.ID, "error_code", githubapp.ErrCodePermissionDenied,
					"installation_id", *project.GitHubInstallationID)
			} else {
				slog.WarnContext(ctx, "GitHub App token refused: default permissions intersection with app grant is empty",
					"project_id", project.ID, "installation_id", *project.GitHubInstallationID)
			}
			updateProjectGitHubAppStatusWithSeams(ctx, seams, project, store.GitHubAppStateDegraded,
				githubapp.ErrCodePermissionDenied, msg)
			return "", "", nil, &githubapp.TokenMintError{
				ErrorCode: githubapp.ErrCodePermissionDenied,
				Message:   msg,
			}
		}
	}

	installationID := *project.GitHubInstallationID
	repos := []string{grant.Repo}
	ownerRepo := grant.Owner + "/" + grant.Repo
	if len(overrideRepos) > 0 {
		repos = overrideRepos
		canonical := make([]string, len(overrideRepos))
		lowerOwner := strings.ToLower(grant.Owner)
		for i, r := range overrideRepos {
			canonical[i] = lowerOwner + "/" + strings.ToLower(r)
		}
		ownerRepo = strings.Join(canonical, ",")
	}
	appID := s.githubAppConfiguredID()
	apiBase := s.githubAppAPIBase()
	permKey := canonicalGitHubTokenPermKey(perms)

	if useCache {
		if cachedToken, cachedExp, cachedPerms, ok := s.githubTokenCache.get(project.ID, permKey, appID, apiBase, installationID, ownerRepo); ok {
			if len(cachedPerms) == 0 {
				cachedPerms = githubapp.TokenPermissionsToMap(perms)
			}
			return cachedToken, cachedExp.UTC().Format("2006-01-02T15:04:05Z"), cachedPerms, nil
		}
	}

	client, err := s.getGitHubAppClient()
	if err != nil {
		// Classify the client-creation error: it could be a missing app_id,
		// a missing/corrupt private key, or a file-read failure.
		errorCode := githubapp.ErrCodeTokenMintFailed
		if mintErr, ok := err.(*githubapp.TokenMintError); ok {
			errorCode = mintErr.ErrorCode
		} else if strings.Contains(err.Error(), "private key") || strings.Contains(err.Error(), "PEM") {
			errorCode = githubapp.ErrCodePrivateKeyInvalid
		}
		// The stored status is shown to users: fixed text for the code; the
		// error itself reaches only the log, rendered (ptone/scion#7498).
		// Under dry-run preview (simulate), log at Info with dry_run=true.
		if seams.dryRun {
			slog.InfoContext(ctx, "GitHub App client unavailable", "dry_run", true, "project_id", project.ID,
				"error_code", errorCode, "error", upstreamText(err.Error()))
		} else {
			slog.ErrorContext(ctx, "GitHub App client unavailable", "project_id", project.ID,
				"error_code", errorCode, "error", upstreamText(err.Error()))
		}
		updateProjectGitHubAppStatusWithSeams(ctx, seams, project, store.GitHubAppStateError,
			errorCode, githubAppStatusMessage(errorCode))
		return "", "", nil, err
	}

	// Always repository-scoped, never installation-wide: the API takes bare
	// repo names, and the coverage check above pinned the installation account.
	token, err := client.MintInstallationToken(ctx, installationID, repos, perms)
	if err != nil {
		// Classify the error and update project status
		var mintErr *githubapp.TokenMintError
		errorCode := githubapp.ErrCodeTokenMintFailed
		errorMessage := githubAppStatusMessage(errorCode)
		upstream := ""
		if ok := isTokenMintError(err, &mintErr); ok {
			errorCode = mintErr.ErrorCode
			errorMessage = mintErr.Message
			upstream = mintErr.UpstreamDetail()
		}
		// The stored status is shown to users: Message is fixed per code;
		// GitHub's text and the error reach only the log, rendered
		// (ptone/scion#7498). Under dry-run preview (simulate), log at Info
		// with dry_run=true rather than Error so dry-run mint failures never
		// trigger operational error alerts while keeping diagnostics visible.
		if seams.dryRun {
			slog.InfoContext(ctx, "GitHub App token mint failed", "dry_run", true, "project_id", project.ID,
				"error_code", errorCode, "error", upstreamText(err.Error()), "upstream", upstreamText(upstream))
		} else {
			slog.ErrorContext(ctx, "GitHub App token mint failed", "project_id", project.ID,
				"error_code", errorCode, "error", upstreamText(err.Error()), "upstream", upstreamText(upstream))
		}

		state := store.GitHubAppStateError
		if errorCode == githubapp.ErrCodePermissionDenied {
			state = store.GitHubAppStateDegraded
		}
		updateProjectGitHubAppStatusWithSeams(ctx, seams, project, state, errorCode, errorMessage)
		return "", "", nil, err
	}

	grantedPerms := make(map[string]string, len(token.Permissions))
	for k, v := range token.Permissions {
		grantedPerms[k] = v
	}
	if len(grantedPerms) == 0 {
		grantedPerms = githubapp.TokenPermissionsToMap(perms)
	}

	if useCache {
		s.githubTokenCache.put(project.ID, permKey, appID, apiBase, installationID, ownerRepo, token.Token, token.ExpiresAt, grantedPerms)
	}

	// Cache rate limit info
	if rl := client.GetRateLimit(); rl != nil {
		s.mu.Lock()
		s.githubAppRateLimit = rl
		s.mu.Unlock()
	}

	// Success — update project status (primary mints only; extra-read mints and
	// dry-run preview never mutate project.GitHubAppStatus or publish project-updated).
	if seams.persistStatus && !seams.dryRun {
		now := timeNow()
		project.GitHubAppStatus = &store.GitHubAppProjectStatus{
			State:         store.GitHubAppStateOK,
			LastTokenMint: &now,
			LastChecked:   now,
		}
		if err := seams.store.UpdateProjectGitHubAppStatus(ctx, project.ID, project.GitHubAppStatus); err != nil {
			slog.WarnContext(ctx, "Failed to update project status after successful token mint", "error", err)
		} else if seams.events != nil {
			seams.events.PublishProjectUpdated(ctx, project)
		}
	}

	return token.Token, token.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"), grantedPerms, nil
}

// updateProjectGitHubAppStatus is a helper to update a project's GitHub App status
// via a narrow status-only store write so concurrent project updates are never reverted.
// In dry-run preview (isDryRunPreview(ctx)), it is a no-op so simulate never writes
// project status or publishes project-updated events.
func (s *Server) updateProjectGitHubAppStatus(ctx context.Context, project *store.Project, state, errorCode, errorMessage string) {
	updateProjectGitHubAppStatusWithSeams(ctx, githubMintSeamsForServer(ctx, s, false), project, state, errorCode, errorMessage)
}

// githubAppStatusMessage is the fixed project-status text stored for a
// GitHub App failure that is not a TokenMintError (whose Message is already
// fixed). The status is shown to users, so it never carries error or
// upstream text (ptone/scion#7498).
func githubAppStatusMessage(errorCode string) string {
	switch errorCode {
	case githubapp.ErrCodePrivateKeyInvalid:
		return "The GitHub App private key is missing or invalid. Re-upload it in Admin > Server Config."
	case githubapp.ErrCodeAppNotFound:
		return "GitHub App not found — verify the App ID in Admin > Server Config > GitHub App."
	case githubAppErrAssociationUnauthorized:
		return "The project's GitHub App installation association is not authorized. Re-bind or re-verify the installation."
	case githubAppErrAssociationCheckFailed:
		return "Could not verify the project's GitHub App installation association. See the hub log for details."
	case githubapp.ErrCodePermissionDenied:
		return "The GitHub App does not have the required permissions for this repository. Update the App's permissions on GitHub."
	default:
		return "The GitHub App could not provide a token. See the hub log for details."
	}
}

// isTokenMintError checks if the error is a TokenMintError and assigns it.
func isTokenMintError(err error, target **githubapp.TokenMintError) bool {
	if tme, ok := err.(*githubapp.TokenMintError); ok {
		*target = tme
		return true
	}
	return false
}

// IsGitHubAppConfigured implements GitHubAppTokenMinter.
// It checks AppID only: a configured AppID with a missing or invalid private
// key still enters the mint path so the problem surfaces as a mint error rather
// than being silently ignored. This deliberately differs from
// GitHubAppConfigResponse.Configured, which also requires a private key.
// Safe for concurrent use as GitHubAppConfig may be updated at runtime via the
// admin API or operational settings.
func (s *Server) IsGitHubAppConfigured() bool {
	s.mu.RLock()
	configured := s.config.GitHubAppConfig.AppID != 0
	s.mu.RUnlock()
	return configured
}

// MintGitHubAppTokenForProject implements GitHubAppTokenMinter.
// It mints a GitHub App installation token for the given project.
func (s *Server) MintGitHubAppTokenForProject(ctx context.Context, project *store.Project) (string, string, error) {
	if project.GitHubInstallationID == nil {
		return "", "", nil
	}

	// Check if the app is configured
	if !s.IsGitHubAppConfigured() {
		return "", "", nil
	}

	return s.mintGitHubAppToken(ctx, project)
}

// MintGitHubAppTokenForProjectReadOnly mints a GitHub App installation token
// for project using read-only seams (ReadOnlyStore + noopEventPublisher +
// persistStatus=false) so dry-run probes never write project.GitHubAppStatus
// or emit PublishProjectUpdated events.
func MintGitHubAppTokenForProjectReadOnly(ctx context.Context, s *Server, project *store.Project) (string, string, error) {
	if s == nil || project == nil || project.GitHubInstallationID == nil {
		return "", "", nil
	}
	if !s.IsGitHubAppConfigured() {
		return "", "", nil
	}
	tok, exp, _, err := mintGitHubAppTokenWithSeams(ctx, s, project, nil, false, nil, false, readOnlyGitHubMintSeams(s))
	return tok, exp, err
}
