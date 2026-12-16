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
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projectremote"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// projectRemoteDeps implements projectremote.Deps as a live view over *Server.
type projectRemoteDeps struct {
	s *Server
}

var _ projectremote.Deps = projectRemoteDeps{}

func (d projectRemoteDeps) Store() store.Store { return d.s.store }

func (d projectRemoteDeps) Now() time.Time { return timeNow() }

func (d projectRemoteDeps) AuthorizeProjectUpdate(w http.ResponseWriter, r *http.Request, project *store.Project) bool {
	return d.s.authorize(w, r, projectResource(project), ActionUpdate)
}

func (d projectRemoteDeps) EnforceGitHubBindPermission(w http.ResponseWriter, r *http.Request) bool {
	return d.s.enforceRoutePermission(w, r, githubInstallationBindPermission)
}

func (d projectRemoteDeps) HasGitHubBindPermission(r *http.Request) bool {
	return d.s.routePermissionDecision(r, githubInstallationBindPermission).outcome == routePermissionAllowed
}

func (d projectRemoteDeps) CallerIdentity(ctx context.Context) (projectremote.CallerIdentity, bool) {
	if user := GetUserIdentityFromContext(ctx); user != nil {
		return projectremote.CallerIdentity{UserID: user.ID()}, true
	}
	return projectremote.CallerIdentity{}, false
}

func (d projectRemoteDeps) IsGlobalHubProject(slug string) bool {
	return isGlobalHubProject(slug)
}

func (d projectRemoteDeps) GitHubAppWebHost() string {
	return d.s.githubAppWebHost()
}

func (d projectRemoteDeps) SetGitHubInstallationAssociation(project *store.Project, installationID int64) {
	d.s.setGitHubInstallationAssociation(project, installationID)
}

func (d projectRemoteDeps) InvalidateGitHubAssociation(projectID string) {
	d.s.invalidateGitHubAssociation(projectID)
}

func (d projectRemoteDeps) CanAutoAssociateGitHubInstallation(ctx context.Context, project *store.Project, installationID int64) bool {
	_, err := d.s.authorizeGitHubAppAssociation(ctx, project, installationID)
	return err == nil
}

func (d projectRemoteDeps) AutoAssociateGitHubInstallation(ctx context.Context, projectID, expectedNewRemote string) (*int64, *store.Project) {
	ownerRepo := d.s.githubOwnerRepo(expectedNewRemote)
	if ownerRepo == "" {
		return nil, nil
	}
	installations, err := d.s.store.ListGitHubInstallations(ctx, store.GitHubInstallationFilter{
		Status: store.GitHubInstallationStatusActive,
	})
	if err != nil {
		d.s.projectsLogger().Warn("failed to list GitHub App installations for post-remote-update auto-association",
			"project_id", projectID, "error", err)
		return nil, nil
	}

	probe, err := d.s.store.GetProject(ctx, projectID)
	if err != nil || util.NormalizeGitRemote(probe.GitRemote) != expectedNewRemote || probe.GitHubInstallationID != nil {
		return nil, nil
	}

	var matchedInstallID int64
	for _, inst := range installations {
		if !installationListsRepo(inst, ownerRepo) {
			continue
		}
		if _, authzErr := d.s.authorizeGitHubAppAssociation(ctx, probe, inst.InstallationID); authzErr != nil {
			continue
		}
		matchedInstallID = inst.InstallationID
		break
	}
	if matchedInstallID == 0 {
		return nil, nil
	}

	var (
		associatedID *int64
		refreshed    *store.Project
	)
	txErr := d.s.store.WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockProjectForMembership(ctx, projectID); err != nil {
			return err
		}
		latest, err := tx.GetProject(ctx, projectID)
		if err != nil {
			return err
		}
		// Re-verify under lock so a concurrent second remote update cannot be clobbered.
		if util.NormalizeGitRemote(latest.GitRemote) != expectedNewRemote || latest.GitHubInstallationID != nil {
			return nil
		}
		d.s.setGitHubInstallationAssociation(latest, matchedInstallID)
		if err := tx.UpdateProject(ctx, latest); err != nil {
			return err
		}
		idCopy := matchedInstallID
		associatedID = &idCopy
		refreshed = latest
		return nil
	})
	if txErr != nil {
		d.s.projectsLogger().Warn("failed to persist post-remote-update GitHub App auto-association",
			"project_id", projectID, "installation_id", matchedInstallID, "error", txErr)
		return nil, nil
	}
	if associatedID != nil {
		d.s.invalidateGitHubAssociation(projectID)
	}
	return associatedID, refreshed
}

func (d projectRemoteDeps) CountActiveGitHubTriggers(ctx context.Context, projectID string) (int, error) {
	return countActiveGitHubTriggers(ctx, d.s.store, projectID)
}

func (d projectRemoteDeps) ListProjectSecretKeys(ctx context.Context, projectID string) ([]string, error) {
	if d.s.secretBackend == nil {
		return nil, nil
	}
	metas, err := d.s.secretBackend.List(ctx, secret.Filter{
		Scope:   secret.ScopeProject,
		ScopeID: projectID,
	})
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(metas))
	for _, m := range metas {
		if m.Name != "" {
			keys = append(keys, m.Name)
		}
	}
	return keys, nil
}

func (d projectRemoteDeps) ProjectSSHKeyEnabled() bool {
	return d.s.experimentEnabled(experiments.ProjectSSHKey)
}

func (d projectRemoteDeps) ResolveSSHKnownHosts(rowKnownHosts, host string, port int) bool {
	_, ok := resolveSSHKnownHosts(rowKnownHosts, host, port)
	return ok
}

func (d projectRemoteDeps) AllowedCloneHosts() []string {
	return d.s.config.AllowedCloneHosts
}

func (d projectRemoteDeps) PublishProjectUpdated(ctx context.Context, project *store.Project) {
	d.s.events.PublishProjectUpdated(ctx, project)
}

func (d projectRemoteDeps) EmitAuditEvent(ctx context.Context, event auditevent.EnvelopeV1) {
	if d.s.decisionAuditLogger != nil && d.s.decisionAuditLogger.sink != nil {
		_ = d.s.decisionAuditLogger.sink.Emit(ctx, event)
		return
	}
	if sink, err := auditevent.NewSlogSink(d.s.projectsLogger()); err == nil {
		_ = sink.Emit(ctx, event)
	}
}

func (s *Server) projectRemoteArea() *projectremote.Handlers {
	return projectremote.NewHandlers(projectRemoteDeps{s})
}

func (s *Server) handleProjectGitRemote(w http.ResponseWriter, r *http.Request, projectID string) {
	s.projectRemoteArea().HandleGitRemote(w, r, projectID)
}
