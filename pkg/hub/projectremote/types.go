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

// Package projectremote implements PUT /api/v1/projects/{id}/git-remote and
// shared git-remote URL derivation for git-backed projects.
package projectremote

import (
	"context"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ChangeKind classifies the transition between a project's previous and next git remote.
const (
	ChangeKindUnchanged       = "unchanged"
	ChangeKindTransportOnly   = "transport_only"
	ChangeKindSameOwner       = "same_owner"
	ChangeKindSameProvider    = "same_provider"
	ChangeKindProviderChanged = "provider_changed"
)

// Transport values for RemoteSnapshot and SCMImpact.
const (
	TransportHTTPS = "https"
	TransportSSH   = "ssh"
)

// DefaultBranchFallback is the implicit default branch when LabelDefaultBranch is absent.
const DefaultBranchFallback = "main"

// MaxURLLabelLen caps scion.dev/clone-url and scion.dev/source-url label values.
const MaxURLLabelLen = 2048

// GitHubInstallationBindingAnnotation is the project annotation key recording
// an explicit Hub-admin GitHub App installation binding.
const GitHubInstallationBindingAnnotation = "scion.dev/github-installation-binding"

// UpdateProjectGitRemoteRequest is the JSON request body for PUT /api/v1/projects/{id}/git-remote.
type UpdateProjectGitRemoteRequest struct {
	GitRemote            string  `json:"gitRemote"`
	DefaultBranch        *string `json:"defaultBranch,omitempty"`
	DryRun               bool    `json:"dryRun,omitempty"`
	ReconcileAgents      *bool   `json:"reconcileAgents,omitempty"`
	GitHubInstallationID *int64  `json:"githubInstallationId,omitempty"`
}

// UpdateProjectGitRemoteResponse is the JSON response body for PUT /api/v1/projects/{id}/git-remote.
type UpdateProjectGitRemoteResponse struct {
	Applied    bool            `json:"applied"`
	ChangeKind string          `json:"changeKind"`
	Previous   RemoteSnapshot  `json:"previous"`
	Next       RemoteSnapshot  `json:"next"`
	GitHubApp  GitHubAppImpact `json:"githubApp"`
	SCM        SCMImpact       `json:"scm"`
	Agents     AgentImpact     `json:"agents"`
	Workspace  WorkspaceImpact `json:"workspace"`
	Project    *store.Project  `json:"project,omitempty"`
}

// RemoteSnapshot describes a project's git remote configuration before or after an update.
type RemoteSnapshot struct {
	GitRemote     string `json:"gitRemote"`
	CloneURL      string `json:"cloneUrl"`
	SourceURL     string `json:"sourceUrl"`
	DefaultBranch string `json:"defaultBranch"`
	Provider      string `json:"provider"`
	Transport     string `json:"transport"`
}

// GitHubInstallationSummary is a minimal summary of a GitHub App installation.
type GitHubInstallationSummary struct {
	InstallationID int64  `json:"installationId"`
	AccountLogin   string `json:"accountLogin"`
	AccountType    string `json:"accountType,omitempty"`
}

// GitHubAppImpact summarizes how a git remote update affects GitHub App association,
// extra repositories, and GitHub triggers.
type GitHubAppImpact struct {
	PreviouslyAssociated   bool                        `json:"previouslyAssociated"`
	PreviousInstallationID *int64                      `json:"previousInstallationId"`
	WillUnbind             bool                        `json:"willUnbind"`
	AutoAssociateCandidate *GitHubInstallationSummary  `json:"autoAssociateCandidate"`
	BindableInstallations  []GitHubInstallationSummary `json:"bindableInstallations"`
	ExtraReposCleared      []string                    `json:"extraReposCleared"`
	ActiveTriggerCount     int                         `json:"activeTriggerCount"`
	NewInstallationID      *int64                      `json:"newInstallationId"`
}

// SCMImpact summarizes multi-provider HTTPS secret metadata and SSH deploy key / host pin status.
type SCMImpact struct {
	Provider           string   `json:"provider"`
	Transport          string   `json:"transport"`
	MatchingSecretKeys []string `json:"matchingSecretKeys"`
	ExpectedSecretKeys []string `json:"expectedSecretKeys"`
	SSHKeyConfigured   bool     `json:"sshKeyConfigured"`
	SSHHost            string   `json:"sshHost"`
	SSHPort            int      `json:"sshPort"`
	SSHHostPinned      bool     `json:"sshHostPinned"`
}

// AgentImpact summarizes how existing project agents are affected by the remote update.
type AgentImpact struct {
	Total             int `json:"total"`
	Running           int `json:"running"`
	MatchingOldRemote int `json:"matchingOldRemote"`
	Reconciled        int `json:"reconciled"`
	Stale             int `json:"stale"`
}

// WorkspaceImpact summarizes workspace sharing mode and actionable remediation warnings.
type WorkspaceImpact struct {
	SharingMode       string   `json:"sharingMode"`
	ProjectType       string   `json:"projectType"`
	LocalCheckoutPath string   `json:"localCheckoutPath"`
	Warnings          []string `json:"warnings"`
}

// CallerIdentity identifies the authenticated user invoking the endpoint.
type CallerIdentity struct {
	UserID string
}

// Deps abstracts the Hub server capabilities needed by projectremote handlers.
type Deps interface {
	Store() store.Store
	Now() time.Time

	// Authorization & identity.
	AuthorizeProjectUpdate(w http.ResponseWriter, r *http.Request, project *store.Project) bool
	EnforceGitHubBindPermission(w http.ResponseWriter, r *http.Request) bool
	HasGitHubBindPermission(r *http.Request) bool
	CallerIdentity(ctx context.Context) (CallerIdentity, bool)
	IsGlobalHubProject(slug string) bool

	// GitHub App helpers.
	GitHubAppWebHost() string
	SetGitHubInstallationAssociation(project *store.Project, installationID int64)
	InvalidateGitHubAssociation(projectID string)
	CanAutoAssociateGitHubInstallation(ctx context.Context, project *store.Project, installationID int64) bool
	// AutoAssociateGitHubInstallation attempts post-commit auto-association for projectID
	// only if the project's stored GitRemote still equals expectedNewRemote and remains unbound.
	// Returns the associated installation ID (or nil) and the refreshed project (if updated).
	AutoAssociateGitHubInstallation(ctx context.Context, projectID, expectedNewRemote string) (*int64, *store.Project)
	CountActiveGitHubTriggers(ctx context.Context, projectID string) (int, error)

	// SCM & SSH inspection helpers (metadata only; never returns secret values).
	ListProjectSecretKeys(ctx context.Context, projectID string) ([]string, error)
	ProjectSSHKeyEnabled() bool
	ResolveSSHKnownHosts(rowKnownHosts, host string, port int) bool
	AllowedCloneHosts() []string

	// Events & audit.
	PublishProjectUpdated(ctx context.Context, project *store.Project)
	EmitAuditEvent(ctx context.Context, event auditevent.EnvelopeV1)
}
