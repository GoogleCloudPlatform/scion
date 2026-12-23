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

package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// ProjectService handles project operations.
type ProjectService interface {
	// List returns projects matching the filter criteria.
	List(ctx context.Context, opts *ListProjectsOptions) (*ListProjectsResponse, error)

	// Get returns a single project by ID.
	Get(ctx context.Context, projectID string) (*Project, error)

	// Register registers a project (upsert based on git remote).
	Register(ctx context.Context, req *RegisterProjectRequest) (*RegisterProjectResponse, error)

	// Create creates a project without a contributing broker.
	Create(ctx context.Context, req *CreateProjectRequest) (*Project, error)

	// Update updates project metadata.
	Update(ctx context.Context, projectID string, req *UpdateProjectRequest) (*Project, error)

	// UpdateGitRemote updates a git-backed project's git remote (and optionally
	// its default branch), or runs a dry-run impact preflight when req.DryRun is true
	// (PUT /api/v1/projects/{id}/git-remote).
	UpdateGitRemote(ctx context.Context, projectID string, req *UpdateProjectGitRemoteRequest) (*UpdateProjectGitRemoteResponse, error)

	// Delete removes a project and its agent records. Without opts.Force
	// the hub refuses (409) while the project has agents not yet deleted.
	Delete(ctx context.Context, projectID string, opts *DeleteProjectOptions) error

	// DeleteWithResult removes a project like Delete and returns any kept
	// storage items when the Hub answers 200 OK instead of 204 No Content.
	DeleteWithResult(ctx context.Context, projectID string, opts *DeleteProjectOptions) (*DeleteProjectResult, error)

	// Leave removes the caller's own direct roles on the project
	// (POST /api/v1/projects/{id}/leave). With dryRun the hub computes the
	// result and changes nothing.
	Leave(ctx context.Context, projectID string, dryRun bool) (*LeaveProjectResult, error)

	// AssignableRoles lists the project-scoped membership roles with
	// whether the caller could grant each one through the members PUT
	// (GET /api/v1/projects/{id}/members/assignable-roles).
	AssignableRoles(ctx context.Context, projectID string) ([]AssignableProjectRole, error)

	// GetApp returns the bound Scion Application and snapshot metadata for
	// projectID (GET /api/v1/projects/{id}/app).
	GetApp(ctx context.Context, projectID string) (*ProjectAppResponse, error)

	// AttachApp previews (dryRun=true) or applies a late-bind attach of a Scion
	// Application onto an existing unbound project (POST /api/v1/projects/{id}/app/attach).
	AttachApp(ctx context.Context, projectID string, req *ProjectAppAttachRequest) (*ProjectAppUpgradeResponse, error)

	// UpgradeApp previews (dryRun=true) or applies an upgrade of the project's
	// bound Scion Application (POST /api/v1/projects/{id}/app/upgrade).
	UpgradeApp(ctx context.Context, projectID string, req *ProjectAppUpgradeRequest) (*ProjectAppUpgradeResponse, error)

	// RollbackApp previews (dryRun=true) or restores a retained application
	// snapshot from binding history (POST /api/v1/projects/{id}/app/rollback).
	RollbackApp(ctx context.Context, projectID string, req *ProjectAppRollbackRequest) (*ProjectAppUpgradeResponse, error)

	// DetachApp detaches the bound Scion Application from projectID and clears
	// app-managed markers (POST /api/v1/projects/{id}/app/detach).
	DetachApp(ctx context.Context, projectID string, req *ProjectAppDetachRequest) (*ProjectAppDetachResponse, error)

	// SyncApp re-snapshots a workstation-local (source_kind=local) Scion
	// Application from disk (POST /api/v1/projects/{id}/app/sync).
	SyncApp(ctx context.Context, projectID string, req *ProjectAppSyncRequest) (*ProjectAppSyncResponse, error)

	// ListAgents returns agents in a project.
	ListAgents(ctx context.Context, projectID string, opts *ListAgentsOptions) (*ListAgentsResponse, error)

	// ListProviders returns runtime brokers providing services to a project.
	ListProviders(ctx context.Context, projectID string) (*ListProvidersResponse, error)

	// AddProvider adds a broker as a provider to a project.
	AddProvider(ctx context.Context, projectID string, req *AddProviderRequest) (*AddProviderResponse, error)

	// RemoveProvider removes a broker from a project.
	RemoveProvider(ctx context.Context, projectID, brokerID string) error

	// GetAgent returns an agent by ID or slug within a project.
	GetAgent(ctx context.Context, projectID, agentID string) (*Agent, error)

	// DeleteAgent removes an agent by ID or slug within a project.
	DeleteAgent(ctx context.Context, projectID, agentID string, opts *DeleteAgentOptions) error

	// GetSettings retrieves project settings.
	GetSettings(ctx context.Context, projectID string) (*ProjectSettings, error)

	// UpdateSettings updates project settings.
	UpdateSettings(ctx context.Context, projectID string, settings *ProjectSettings) (*ProjectSettings, error)

	// GetResolvedSettings retrieves the per-setting report of project
	// annotations and hub defaults (GET /settings/resolved).
	GetResolvedSettings(ctx context.Context, projectID string) (*ResolvedProjectSettings, error)

	// GetSettingsBody and GetResolvedSettingsBody make the same reads as
	// GetSettings and GetResolvedSettings and return the Hub's response
	// body unchanged, for output that must show the response as received.
	GetSettingsBody(ctx context.Context, projectID string) (json.RawMessage, error)
	GetResolvedSettingsBody(ctx context.Context, projectID string) (json.RawMessage, error)

	// UpdateSettingsFields sends a settings PUT whose body is exactly
	// fields: only those keys change (the Hub merges per key), and an
	// explicit null or "" is sent as given, so it can clear a field.
	// Refusals are returned as *SettingsError.
	UpdateSettingsFields(ctx context.Context, projectID string, fields map[string]interface{}) (*ProjectSettingsSaveResult, error)

	// UpdateGCPIdentityDefaults writes only the default GCP identity fields
	// of the project settings; every other setting keeps its stored value.
	UpdateGCPIdentityDefaults(ctx context.Context, projectID string, update *ProjectGCPIdentityDefaultsUpdate) (*ProjectSettings, error)

	// Clone creates a new project seeded from an existing project's configuration.
	Clone(ctx context.Context, sourceID string, req CloneProjectRequest) (*Project, error)

	// ExportInventory inspects a project's exportable and excluded items,
	// dependency graph, requirements, and metadata defaults.
	ExportInventory(ctx context.Context, projectID string, sel *ProjectBundleSelection) (*ExportProjectBundleInventory, error)

	// Export downloads a portable .scion-project.tgz template bundle (or
	// manifest YAML when ManifestOnly is set) for a project.
	Export(ctx context.Context, projectID string, req *ExportProjectBundleRequest) (*ExportProjectBundleResult, error)

	// ImportDryRun uploads a bundle with dryRun=true and returns the import plan.
	ImportDryRun(ctx context.Context, req ImportProjectBundleRequest, bundle io.Reader) (*ImportProjectBundlePlan, error)

	// Import uploads and imports a bundle into a new project.
	Import(ctx context.Context, req ImportProjectBundleRequest, bundle io.Reader) (*ImportProjectBundleResponse, error)

	// ImportChecklist re-derives the post-import setup checklist for a project.
	ImportChecklist(ctx context.Context, projectID string) (*ImportProjectBundleChecklistResponse, error)

	// GetGitHubTriggerSettings retrieves the project's GitHub trigger source
	// settings, readiness, and repository routing status
	// (GET /api/v1/projects/{id}/trigger-sources/github).
	GetGitHubTriggerSettings(ctx context.Context, projectID string) (*ProjectGitHubTriggerSettings, error)

	// UpdateGitHubTriggerSettings updates the project's GitHub trigger source
	// settings (PUT /api/v1/projects/{id}/trigger-sources/github).
	UpdateGitHubTriggerSettings(ctx context.Context, projectID string, req *UpdateProjectGitHubTriggerSettingsRequest) (*ProjectGitHubTriggerSettings, error)

	// GetJiraTriggerSettings retrieves the project's Jira trigger source
	// settings and readiness warnings
	// (GET /api/v1/projects/{id}/trigger-sources/jira).
	GetJiraTriggerSettings(ctx context.Context, projectID string) (*ProjectJiraTriggerSettings, error)

	// UpdateJiraTriggerSettings updates the project's Jira trigger source
	// settings (PUT /api/v1/projects/{id}/trigger-sources/jira).
	UpdateJiraTriggerSettings(ctx context.Context, projectID string, req *UpdateProjectJiraTriggerSettingsRequest) (*ProjectJiraTriggerSettings, error)

	// GetGitHub retrieves the project's GitHub App integration read model
	// (GET /api/v1/projects/{id}/github).
	GetGitHub(ctx context.Context, projectID string) (*ProjectGitHub, error)

	// BindGitHubInstallation binds a GitHub App installation to a project
	// (PUT /api/v1/projects/{id}/github-installation).
	BindGitHubInstallation(ctx context.Context, projectID string, installationID int64) (*BindGitHubInstallationResponse, error)

	// UnbindGitHubInstallation removes the GitHub App installation association
	// from a project (DELETE /api/v1/projects/{id}/github-installation).
	UnbindGitHubInstallation(ctx context.Context, projectID string) error

	// SetGitHubPermissions replaces the project's custom GitHub App token
	// permissions (PUT /api/v1/projects/{id}/github-permissions).
	SetGitHubPermissions(ctx context.Context, projectID string, perms GitHubTokenPermissions) (*GitHubTokenPermissions, error)

	// ResetGitHubPermissions resets the project's GitHub App token permissions
	// back to defaults (DELETE /api/v1/projects/{id}/github-permissions).
	ResetGitHubPermissions(ctx context.Context, projectID string) error

	// SetGitHubExtraRepos replaces the project's extra read-only repositories
	// list with compare-and-set version checking
	// (PUT /api/v1/projects/{id}/github-extra-repos).
	SetGitHubExtraRepos(ctx context.Context, projectID string, repos []string, expectedVersion string) (*ProjectGitHubExtraRepos, error)

	// ClearGitHubExtraRepos removes all extra read-only repositories from a
	// project (DELETE /api/v1/projects/{id}/github-extra-repos).
	ClearGitHubExtraRepos(ctx context.Context, projectID string, expectedVersion string) (*ProjectGitHubExtraRepos, error)

	// GetGitSSHKey retrieves the public metadata of the project's dedicated Git SSH key
	// (GET /api/v1/projects/{id}/git/ssh-key).
	GetGitSSHKey(ctx context.Context, projectID string) (*ProjectGitSSHKey, error)

	// PutGitSSHKey generates or uploads the project's dedicated Git SSH key using
	// optimistic concurrency (PUT /api/v1/projects/{id}/git/ssh-key).
	PutGitSSHKey(ctx context.Context, projectID string, req *PutProjectGitSSHKeyRequest) (*ProjectGitSSHKey, error)

	// DeleteGitSSHKey removes the project's dedicated Git SSH key
	// (DELETE /api/v1/projects/{id}/git/ssh-key).
	DeleteGitSSHKey(ctx context.Context, projectID string) error

	// GetGitSSHKnownHosts retrieves the project's pinned known_hosts entries
	// (GET /api/v1/projects/{id}/git/ssh-known-hosts).
	GetGitSSHKnownHosts(ctx context.Context, projectID string) (*ProjectGitSSHKnownHosts, error)

	// PutGitSSHKnownHosts updates the project's pinned known_hosts entries using
	// optimistic concurrency (PUT /api/v1/projects/{id}/git/ssh-known-hosts).
	PutGitSSHKnownHosts(ctx context.Context, projectID string, req *PutProjectGitSSHKnownHostsRequest) (*ProjectGitSSHKnownHosts, error)

	// ScanGitSSHKnownHosts scans a remote SSH host for its host keys without persisting them
	// (POST /api/v1/projects/{id}/git/ssh-known-hosts/scan).
	ScanGitSSHKnownHosts(ctx context.Context, projectID string, req *ScanProjectGitSSHKnownHostsRequest) (*ScanProjectGitSSHKnownHostsResponse, error)

	// ListSharedDirs lists the shared directories declared on projectID
	// (GET /api/v1/projects/{id}/shared-dirs).
	ListSharedDirs(ctx context.Context, projectID string) ([]SharedDirEntry, error)

	// StartWorkspaceMigration runs preflight (when DryRun is true) or starts an
	// in-place workspace mode migration for a project
	// (POST /api/v1/projects/{id}/workspace-migrations).
	// When preflight blocks on a non-dry-run request (HTTP 409), it returns
	// *WorkspaceMigrationPreflightError.
	StartWorkspaceMigration(ctx context.Context, projectID string, req *StartWorkspaceMigrationRequest) (*WorkspaceMigrationResponse, error)

	// GetLatestWorkspaceMigration returns the most recent workspace migration
	// record for a project (GET /api/v1/projects/{id}/workspace-migrations/latest).
	GetLatestWorkspaceMigration(ctx context.Context, projectID string) (*WorkspaceMigration, error)

	// ReincarnateWorkspaceMigration starts a post-commit batch reincarnation for
	// an existing workspace migration
	// (POST /api/v1/projects/{id}/workspace-migrations/{mid}/reincarnate).
	ReincarnateWorkspaceMigration(ctx context.Context, projectID, migrationID string, req *ReincarnateWorkspaceMigrationRequest) (*WorkspaceMigration, error)
}

// projectService is the implementation of ProjectService.
type projectService struct {
	c *client
}

// ListProjectsOptions configures project list filtering.
type ListProjectsOptions struct {
	GitRemote string // Filter by git remote (exact or prefix)
	BrokerID  string // Filter by contributing broker
	Name      string // Filter by exact name (case-insensitive)
	Slug      string // Filter by exact slug (case-insensitive)
	Labels    map[string]string
	Page      apiclient.PageOptions
}

// ListProjectsResponse is the response from listing projects.
type ListProjectsResponse struct {
	Projects []Project
	Page     apiclient.PageResult
}

// RegisterProjectRequest is the request for registering a project.
type RegisterProjectRequest struct {
	ID        string            `json:"id,omitempty"` // Client-provided project ID (from project_id setting)
	Name      string            `json:"name"`
	GitRemote string            `json:"gitRemote"`
	Path      string            `json:"path,omitempty"`
	BrokerID  string            `json:"brokerId,omitempty"` // Link to existing broker (two-phase flow)
	Broker    *BrokerInfo       `json:"broker,omitempty"`   // DEPRECATED: Use BrokerID with two-phase registration
	Profiles  []string          `json:"profiles,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// BrokerInfo describes the registering broker.
type BrokerInfo struct {
	ID           string              `json:"id,omitempty"`
	Name         string              `json:"name"`
	Version      string              `json:"version"`
	Capabilities *BrokerCapabilities `json:"capabilities,omitempty"`
	Profiles     []BrokerProfile     `json:"profiles,omitempty"`
}

// RegisterProjectResponse is the response from registering a project.
type RegisterProjectResponse struct {
	Project     *Project       `json:"project"`
	Broker      *RuntimeBroker `json:"broker,omitempty"`      // Populated if brokerId or broker provided
	Created     bool           `json:"created"`               // True if project was newly created
	Matches     []ProjectMatch `json:"matches,omitempty"`     // Populated when multiple projects share the same git remote
	BrokerToken string         `json:"brokerToken,omitempty"` // DEPRECATED: use two-phase registration
	SecretKey   string         `json:"secretKey,omitempty"`   // DEPRECATED: secrets only from /brokers/join
}

// ProjectMatch holds summary information about a project for disambiguation.
type ProjectMatch struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Slug string `json:"slug"`
}

// CreateProjectRequest is the request for creating a project without a broker.
type CreateProjectRequest struct {
	ID        string `json:"id,omitempty"`
	Slug      string `json:"slug,omitempty"`
	Name      string `json:"name"`
	GitRemote string `json:"gitRemote,omitempty"`
	// WorkspaceMode is the create-only workspace sharing mode: "shared",
	// "per-agent" or "worktree-per-agent" (git only). On a project without a
	// git remote, "per-agent" gives each agent an empty private directory.
	// The hub validates the value; empty means the server default.
	WorkspaceMode string            `json:"workspaceMode,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
}

// UpdateProjectRequest is the request for updating a project.
//
// Labels uses RFC 7396 merge semantics: omitted keys keep their stored values,
// non-nil string pointers set or replace the key, and nil values (JSON null)
// delete the key. An empty or whitespace-only string also clears
// scion.dev/default-branch back to the implicit "main" fallback.
type UpdateProjectRequest struct {
	Name                   string             `json:"name,omitempty"`
	Slug                   string             `json:"slug,omitempty"`
	Labels                 map[string]*string `json:"labels,omitempty"`
	Annotations            map[string]string  `json:"annotations,omitempty"`
	DefaultRuntimeBrokerID string             `json:"defaultRuntimeBrokerId,omitempty"`
}

// UpdateProjectGitRemoteRequest is the request for PUT /api/v1/projects/{id}/git-remote.
type UpdateProjectGitRemoteRequest struct {
	GitRemote            string  `json:"gitRemote"`
	DefaultBranch        *string `json:"defaultBranch,omitempty"`
	DryRun               bool    `json:"dryRun,omitempty"`
	ReconcileAgents      *bool   `json:"reconcileAgents,omitempty"`
	GitHubInstallationID *int64  `json:"githubInstallationId,omitempty"`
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

// GitHubInstallationSummary summarizes a GitHub App installation candidate.
type GitHubInstallationSummary struct {
	InstallationID int64  `json:"installationId"`
	AccountLogin   string `json:"accountLogin"`
	AccountType    string `json:"accountType,omitempty"`
}

// GitHubAppRemoteImpact summarizes GitHub App impact for a git remote update.
type GitHubAppRemoteImpact struct {
	PreviouslyAssociated   bool                        `json:"previouslyAssociated"`
	PreviousInstallationID *int64                      `json:"previousInstallationId"`
	WillUnbind             bool                        `json:"willUnbind"`
	AutoAssociateCandidate *GitHubInstallationSummary  `json:"autoAssociateCandidate"`
	BindableInstallations  []GitHubInstallationSummary `json:"bindableInstallations"`
	ExtraReposCleared      []string                    `json:"extraReposCleared"`
	ActiveTriggerCount     int                         `json:"activeTriggerCount"`
	NewInstallationID      *int64                      `json:"newInstallationId"`
}

// SCMRemoteImpact summarizes multi-provider HTTPS secret metadata and SSH host-key status.
type SCMRemoteImpact struct {
	Provider           string   `json:"provider"`
	Transport          string   `json:"transport"`
	MatchingSecretKeys []string `json:"matchingSecretKeys"`
	ExpectedSecretKeys []string `json:"expectedSecretKeys"`
	SSHKeyConfigured   bool     `json:"sshKeyConfigured"`
	SSHHost            string   `json:"sshHost"`
	SSHPort            int      `json:"sshPort"`
	SSHHostPinned      bool     `json:"sshHostPinned"`
}

// AgentRemoteImpact summarizes how existing project agents are affected.
type AgentRemoteImpact struct {
	Total             int `json:"total"`
	Running           int `json:"running"`
	MatchingOldRemote int `json:"matchingOldRemote"`
	Reconciled        int `json:"reconciled"`
	Stale             int `json:"stale"`
}

// WorkspaceRemoteImpact summarizes workspace sharing mode and actionable warnings.
type WorkspaceRemoteImpact struct {
	SharingMode       string   `json:"sharingMode"`
	ProjectType       string   `json:"projectType"`
	LocalCheckoutPath string   `json:"localCheckoutPath"`
	Warnings          []string `json:"warnings"`
}

// UpdateProjectGitRemoteResponse is the response from PUT /api/v1/projects/{id}/git-remote.
type UpdateProjectGitRemoteResponse struct {
	Applied    bool                  `json:"applied"`
	ChangeKind string                `json:"changeKind"`
	Previous   RemoteSnapshot        `json:"previous"`
	Next       RemoteSnapshot        `json:"next"`
	GitHubApp  GitHubAppRemoteImpact `json:"githubApp"`
	SCM        SCMRemoteImpact       `json:"scm"`
	Agents     AgentRemoteImpact     `json:"agents"`
	Workspace  WorkspaceRemoteImpact `json:"workspace"`
	Project    *Project              `json:"project,omitempty"`
}

// ListProvidersResponse is the response from listing project providers.
type ListProvidersResponse struct {
	Providers []ProjectProvider `json:"providers"`
}

// ProviderCount returns the number of providers.
func (r *ListProvidersResponse) ProviderCount() int {
	if r == nil {
		return 0
	}
	return len(r.Providers)
}

// ProviderNames returns the broker names of all providers.
func (r *ListProvidersResponse) ProviderNames() []string {
	if r == nil {
		return nil
	}
	names := make([]string, len(r.Providers))
	for i, p := range r.Providers {
		names[i] = p.BrokerName
	}
	return names
}

// AddProviderRequest is the request for adding a broker as a project provider.
type AddProviderRequest struct {
	BrokerID  string `json:"brokerId"`
	LocalPath string `json:"localPath,omitempty"`
}

// AddProviderResponse is the response after adding a provider.
type AddProviderResponse struct {
	Provider *ProjectProvider `json:"provider"`
}

// List returns projects matching the filter criteria.
func (s *projectService) List(ctx context.Context, opts *ListProjectsOptions) (*ListProjectsResponse, error) {
	query := url.Values{}
	if opts != nil {
		if opts.GitRemote != "" {
			query.Set("gitRemote", opts.GitRemote)
		}
		if opts.BrokerID != "" {
			query.Set("brokerId", opts.BrokerID)
		}
		if opts.Name != "" {
			query.Set("name", opts.Name)
		}
		if opts.Slug != "" {
			query.Set("slug", opts.Slug)
		}
		for k, v := range opts.Labels {
			query.Add("label", fmt.Sprintf("%s=%s", k, v))
		}
		opts.Page.ToQuery(query)
	}

	resp, err := s.c.getWithQuery(ctx, "/api/v1/projects", query, nil)
	if err != nil {
		return nil, err
	}

	type listResponse struct {
		Projects   []Project `json:"projects"`
		NextCursor string    `json:"nextCursor,omitempty"`
		TotalCount int       `json:"totalCount,omitempty"`
	}

	result, err := apiclient.DecodeRequired[listResponse](resp)
	if err != nil {
		return nil, err
	}

	return &ListProjectsResponse{
		Projects: result.Projects,
		Page: apiclient.PageResult{
			NextCursor: result.NextCursor,
			TotalCount: result.TotalCount,
		},
	}, nil
}

// Get returns a single project by ID.
func (s *projectService) Get(ctx context.Context, projectID string) (*Project, error) {
	resp, err := s.c.get(ctx, "/api/v1/projects/"+url.PathEscape(projectID), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[Project](resp)
}

// Register registers a project (upsert based on git remote).
func (s *projectService) Register(ctx context.Context, req *RegisterProjectRequest) (*RegisterProjectResponse, error) {
	resp, err := s.c.post(ctx, "/api/v1/projects/register", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[RegisterProjectResponse](resp)
}

// Create creates a project without a contributing broker.
func (s *projectService) Create(ctx context.Context, req *CreateProjectRequest) (*Project, error) {
	resp, err := s.c.post(ctx, "/api/v1/projects", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[Project](resp)
}

// Update updates project metadata.
func (s *projectService) Update(ctx context.Context, projectID string, req *UpdateProjectRequest) (*Project, error) {
	resp, err := s.c.patch(ctx, "/api/v1/projects/"+url.PathEscape(projectID), req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[Project](resp)
}

// UpdateGitRemote updates a git-backed project's git remote (or runs a dry-run preflight).
func (s *projectService) UpdateGitRemote(ctx context.Context, projectID string, req *UpdateProjectGitRemoteRequest) (*UpdateProjectGitRemoteResponse, error) {
	resp, err := s.c.put(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/git-remote", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[UpdateProjectGitRemoteResponse](resp)
}

// DeleteProjectOptions configures project deletion.
type DeleteProjectOptions struct {
	// Force deletes the project even while it has agents whose runtime
	// deletion is not confirmed. Without it the hub refuses such a delete
	// with 409 conflict, listing the agents in the error details.
	Force bool
}

// StorageKeptItem describes a storage location kept when deleting a project
// (for example shared project storage unreachable by the Hub, or a Runtime
// Broker project directory kept with 409 because another instance or agent
// still uses it).
type StorageKeptItem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// DeleteProjectResult is the decoded outcome of DELETE /api/v1/projects/{id}.
// StorageKept is empty when the Hub answered 204 No Content.
type DeleteProjectResult struct {
	StorageKept []StorageKeptItem `json:"storageKept,omitempty"`
}

// Delete removes a project and its agent records. Without opts.Force the
// hub refuses while the project has agents that are not deleted yet.
func (s *projectService) Delete(ctx context.Context, projectID string, opts *DeleteProjectOptions) error {
	_, err := s.DeleteWithResult(ctx, projectID, opts)
	return err
}

// DeleteWithResult removes a project and returns any kept-storage items
// reported when the Hub responds 200 OK instead of 204 No Content.
func (s *projectService) DeleteWithResult(ctx context.Context, projectID string, opts *DeleteProjectOptions) (*DeleteProjectResult, error) {
	path := "/api/v1/projects/" + url.PathEscape(projectID)
	if opts != nil && opts.Force {
		path += "?force=true"
	}
	resp, err := s.c.delete(ctx, path, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNoContent {
		_ = resp.Body.Close()
		return &DeleteProjectResult{}, nil
	}
	return apiclient.DecodeRequired[DeleteProjectResult](resp)
}

// LeaveProjectResult is the response of POST /api/v1/projects/{id}/leave.
type LeaveProjectResult struct {
	ProjectID          string                  `json:"projectId"`
	DryRun             bool                    `json:"dryRun"`
	RemovedRoles       []string                `json:"removedRoles"`
	RemainingAccess    string                  `json:"remainingAccess"`
	Agents             LeaveProjectAgents      `json:"agents"`
	ProjectBoundTokens LeaveProjectTokenCounts `json:"projectBoundTokens"`
	WillBeHeld         bool                    `json:"willBeHeld"`
}

// LeaveProjectAgents lists the agents the caller roots in the project. The
// hub caps Items; Count is exact and Truncated reports a cut list.
type LeaveProjectAgents struct {
	Count     int                     `json:"count"`
	Truncated bool                    `json:"truncated"`
	Items     []LeaveProjectAgentItem `json:"items"`
}

// LeaveProjectAgentItem is one agent of a LeaveProjectResult.
type LeaveProjectAgentItem struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Phase string `json:"phase"`
}

// LeaveProjectTokenCounts counts the caller's access tokens limited to the
// project that the leave revoked (dry run: would revoke).
type LeaveProjectTokenCounts struct {
	Revoked int `json:"revoked"`
}

// Leave removes the caller's own direct roles on the project. A caller who
// is not a direct member of the project, or a project that does not exist,
// gets the same 404.
func (s *projectService) Leave(ctx context.Context, projectID string, dryRun bool) (*LeaveProjectResult, error) {
	body := map[string]bool{"dryRun": dryRun}
	resp, err := s.c.post(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/leave", body, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[LeaveProjectResult](resp)
}

// ListAgents returns agents in a project.
func (s *projectService) ListAgents(ctx context.Context, projectID string, opts *ListAgentsOptions) (*ListAgentsResponse, error) {
	query := url.Values{}
	if opts != nil {
		if opts.Phase != "" {
			query.Set("phase", opts.Phase)
		}
		if opts.RuntimeBrokerID != "" {
			query.Set("runtimeBrokerId", opts.RuntimeBrokerID)
		}
		for k, v := range opts.Labels {
			query.Add("label", fmt.Sprintf("%s=%s", k, v))
		}
		if opts.OwnerID != "" {
			query.Set("ownerId", opts.OwnerID)
		}
		if opts.AncestorID != "" {
			query.Set("ancestorId", opts.AncestorID)
		}
		if opts.HarnessConfig != "" {
			query.Set("harnessConfig", opts.HarnessConfig)
		}
		for _, id := range opts.IDs {
			query.Add("id", id)
		}
		if opts.LineageRootID != "" {
			query.Set("lineageRootId", opts.LineageRootID)
		}
		opts.Page.ToQuery(query)
	}

	resp, err := s.c.getWithQuery(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/agents", query, nil)
	if err != nil {
		return nil, err
	}

	type listResponse struct {
		Agents     []Agent `json:"agents"`
		NextCursor string  `json:"nextCursor,omitempty"`
		TotalCount int     `json:"totalCount,omitempty"`
	}

	result, err := apiclient.DecodeRequired[listResponse](resp)
	if err != nil {
		return nil, err
	}

	return &ListAgentsResponse{
		Agents: result.Agents,
		Page: apiclient.PageResult{
			NextCursor: result.NextCursor,
			TotalCount: result.TotalCount,
		},
	}, nil
}

// ListProviders returns runtime brokers providing services to a project.
func (s *projectService) ListProviders(ctx context.Context, projectID string) (*ListProvidersResponse, error) {
	resp, err := s.c.get(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/providers", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ListProvidersResponse](resp)
}

// AddProvider adds a broker as a provider to a project.
func (s *projectService) AddProvider(ctx context.Context, projectID string, req *AddProviderRequest) (*AddProviderResponse, error) {
	resp, err := s.c.post(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/providers", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[AddProviderResponse](resp)
}

// RemoveProvider removes a broker from a project.
func (s *projectService) RemoveProvider(ctx context.Context, projectID, brokerID string) error {
	resp, err := s.c.delete(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/providers/"+url.PathEscape(brokerID), nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// GetSettings retrieves project settings.
func (s *projectService) GetSettings(ctx context.Context, projectID string) (*ProjectSettings, error) {
	resp, err := s.c.get(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/settings", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectSettings](resp)
}

// UpdateSettings updates project settings. The server merges the PUT
// field by field: a field left out of the body, or sent as null, keeps its
// stored value, and a field's empty value clears it. ProjectSettings drops
// zero values (omitempty), so through this type only ActiveProfile
// (pointer to "") and DefaultResources (pointer to an empty spec, sent as {})
// can be cleared; other fields (including map fields) cannot be cleared, and
// the tri-state fields cannot be reset to inherit. Use UpdateSettingsFields
// or UpdateGCPIdentityDefaults when clearing fields.
func (s *projectService) UpdateSettings(ctx context.Context, projectID string, settings *ProjectSettings) (*ProjectSettings, error) {
	resp, err := s.c.put(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/settings", settings, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectSettings](resp)
}

// GetResolvedSettings retrieves the per-setting report of project
// annotations and hub defaults. It reports which layers carry a value; it
// does not say which one wins.
func (s *projectService) GetResolvedSettings(ctx context.Context, projectID string) (*ResolvedProjectSettings, error) {
	resp, err := s.c.get(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/settings/resolved", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ResolvedProjectSettings](resp)
}

// GetSettingsBody retrieves project settings as the Hub's response body.
func (s *projectService) GetSettingsBody(ctx context.Context, projectID string) (json.RawMessage, error) {
	return s.getBody(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/settings")
}

// GetResolvedSettingsBody retrieves the resolved settings report as the
// Hub's response body.
func (s *projectService) GetResolvedSettingsBody(ctx context.Context, projectID string) (json.RawMessage, error) {
	return s.getBody(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/settings/resolved")
}

// getBody reads path and returns its JSON body byte for byte.
func (s *projectService) getBody(ctx context.Context, path string) (json.RawMessage, error) {
	resp, err := s.c.get(ctx, path, nil)
	if err != nil {
		return nil, err
	}
	body, err := apiclient.DecodeRequired[json.RawMessage](resp)
	if err != nil {
		return nil, err
	}
	return *body, nil
}

// ProjectSettingsSaveResult is the Hub's answer to a project settings save:
// the settings as stored, the updated settings revision, and advisory warnings
// about the saved values.
type ProjectSettingsSaveResult struct {
	ProjectSettings
	Revision int64    `json:"revision"`
	Warnings []string `json:"warnings,omitempty"`
}

// UpdateSettingsFields sends a settings PUT whose body is exactly fields.
func (s *projectService) UpdateSettingsFields(ctx context.Context, projectID string, fields map[string]interface{}) (*ProjectSettingsSaveResult, error) {
	if len(fields) == 0 {
		return nil, fmt.Errorf("no project settings to change")
	}
	resp, err := s.c.put(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/settings", fields, nil)
	if err != nil {
		return nil, err
	}
	return decodeSettingsResponse[ProjectSettingsSaveResult](resp)
}

// UpdateGCPIdentityDefaults sends a settings PUT whose body carries only the
// fields set in update. The server merges the PUT field by field, so every
// field the body leaves out, identity or not, keeps its stored value.
func (s *projectService) UpdateGCPIdentityDefaults(ctx context.Context, projectID string, update *ProjectGCPIdentityDefaultsUpdate) (*ProjectSettings, error) {
	if update == nil {
		update = &ProjectGCPIdentityDefaultsUpdate{}
	}
	resp, err := s.c.put(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/settings", update, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectSettings](resp)
}

// GetAgent returns an agent by ID or slug within a project.
func (s *projectService) GetAgent(ctx context.Context, projectID, agentID string) (*Agent, error) {
	resp, err := s.c.get(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/agents/"+url.PathEscape(agentID), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[Agent](resp)
}

// DeleteAgent removes an agent by ID or slug within a project.
func (s *projectService) DeleteAgent(ctx context.Context, projectID, agentID string, opts *DeleteAgentOptions) error {
	path := withDeleteAgentQuery("/api/v1/projects/"+url.PathEscape(projectID)+"/agents/"+url.PathEscape(agentID), opts)

	resp, err := s.c.delete(ctx, path, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// Clone creates a new project seeded from an existing project's configuration.
func (s *projectService) Clone(ctx context.Context, sourceID string, req CloneProjectRequest) (*Project, error) {
	resp, err := s.c.post(ctx, "/api/v1/projects/"+url.PathEscape(sourceID)+"/clone", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[Project](resp)
}

// AssignableProjectRole is one project-scoped membership role with the
// caller's ability to grant it. Reason, DenialCode and Details are empty
// when Grantable is true.
type AssignableProjectRole struct {
	ID          string                 `json:"id"`
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	RoleKind    string                 `json:"roleKind"`
	Grantable   bool                   `json:"grantable"`
	Reason      string                 `json:"reason"`
	DenialCode  string                 `json:"denialCode,omitempty"`
	Details     map[string]interface{} `json:"details,omitempty"`
}

// AssignableRoles lists the project's assignable membership roles.
func (s *projectService) AssignableRoles(ctx context.Context, projectID string) ([]AssignableProjectRole, error) {
	resp, err := s.c.get(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/members/assignable-roles", nil)
	if err != nil {
		return nil, err
	}
	out, err := apiclient.DecodeRequired[struct {
		Items []AssignableProjectRole `json:"items"`
	}](resp)
	if err != nil {
		return nil, err
	}
	return out.Items, nil
}

// ProjectAppBindingHistoryEntry records one retained previous snapshot in
// ProjectAppBinding.History (rollback targets).
type ProjectAppBindingHistoryEntry struct {
	Digest  string    `json:"digest"`
	Commit  string    `json:"commit,omitempty"`
	Ref     string    `json:"ref,omitempty"`
	Version string    `json:"version,omitempty"`
	At      time.Time `json:"at"`
	By      string    `json:"by,omitempty"`
}

// ProjectAppLatest reports the latest upstream commit resolved for a bound
// SCM application's tracked ref (design-app.md §4.4).
type ProjectAppLatest struct {
	Commit    string    `json:"commit"`
	CheckedAt time.Time `json:"checkedAt"`
}

// ProjectAppBinding represents a project's bound Scion Application.
type ProjectAppBinding struct {
	ID             string                          `json:"id"`
	ProjectID      string                          `json:"projectId"`
	SourceKind     string                          `json:"sourceKind"`
	SourceURL      string                          `json:"sourceUrl,omitempty"`
	Ref            string                          `json:"ref,omitempty"`
	Commit         string                          `json:"commit,omitempty"`
	Digest         string                          `json:"digest"`
	Name           string                          `json:"name"`
	Version        string                          `json:"version,omitempty"`
	MountName      string                          `json:"mountName"`
	PathOnPATH     bool                            `json:"pathOnPath"`
	DefaultsDigest string                          `json:"defaultsDigest,omitempty"`
	ApplyState     string                          `json:"applyState"`
	History        []ProjectAppBindingHistoryEntry `json:"history,omitempty"`
	Revision       int64                           `json:"revision"`
	CreatedAt      time.Time                       `json:"createdAt"`
	UpdatedAt      time.Time                       `json:"updatedAt"`
	UpdatedBy      string                          `json:"updatedBy,omitempty"`
}

// AppSnapshotSummary represents metadata for a stored application snapshot.
type AppSnapshotSummary struct {
	Digest       string    `json:"digest"`
	Name         string    `json:"name"`
	Version      string    `json:"version,omitempty"`
	MountName    string    `json:"mountName"`
	TotalBytes   int64     `json:"totalBytes"`
	FileCount    int       `json:"fileCount"`
	HasBinaries  bool      `json:"hasBinaries"`
	SourceURL    string    `json:"sourceUrl,omitempty"`
	SourceCommit string    `json:"sourceCommit,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
}

// ProjectAppResponse is returned by GET /api/v1/projects/{id}/app.
type ProjectAppResponse struct {
	Binding  *ProjectAppBinding  `json:"binding"`
	Snapshot *AppSnapshotSummary `json:"snapshot,omitempty"`
	Latest   *ProjectAppLatest   `json:"latest,omitempty"`
}

// GetApp returns the bound Scion Application for projectID.
func (s *projectService) GetApp(ctx context.Context, projectID string) (*ProjectAppResponse, error) {
	resp, err := s.c.get(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/app", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectAppResponse](resp)
}

// GitHubTriggersProjectReadiness is the project-scoped GitHub App readiness
// summary returned on trigger source settings.
type GitHubTriggersProjectReadiness struct {
	Ready                      bool       `json:"ready"`
	MissingEvents              []string   `json:"missing_events"`
	MissingPermissions         []string   `json:"missing_permissions"`
	OptionalMissingEvents      []string   `json:"optional_missing_events,omitempty"`
	OptionalMissingPermissions []string   `json:"optional_missing_permissions,omitempty"`
	AppSlug                    string     `json:"app_slug,omitempty"`
	CheckedAt                  *time.Time `json:"checked_at,omitempty"`
	Error                      string     `json:"error,omitempty"`
}

// ProjectGitHubTriggerPrimaryRef identifies the active primary project for a
// shared repository.
type ProjectGitHubTriggerPrimaryRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ProjectGitHubTriggerRoutingView is the project-scoped repository routing
// status returned on trigger source settings.
type ProjectGitHubTriggerRoutingView struct {
	PrimaryProject *ProjectGitHubTriggerPrimaryRef `json:"primary_project"`
	IsPrimary      bool                            `json:"is_primary"`
	OtherProjects  []string                        `json:"other_projects"`
	Status         string                          `json:"status,omitempty"`
	Redacted       bool                            `json:"redacted,omitempty"`
}

// ProjectGitHubTriggerSettings is the response payload of
// GET/PUT /api/v1/projects/{id}/trigger-sources/github.
type ProjectGitHubTriggerSettings struct {
	UnmatchedCommandReply bool                            `json:"unmatched_command_reply"`
	UnmatchedCommandText  string                          `json:"unmatched_command_text"`
	Readiness             GitHubTriggersProjectReadiness  `json:"readiness"`
	Routing               ProjectGitHubTriggerRoutingView `json:"routing"`
	Warnings              []string                        `json:"warnings,omitempty"`
}

// UpdateProjectGitHubTriggerSettingsRequest is the request body for
// PUT /api/v1/projects/{id}/trigger-sources/github.
type UpdateProjectGitHubTriggerSettingsRequest struct {
	UnmatchedCommandReply bool   `json:"unmatched_command_reply"`
	UnmatchedCommandText  string `json:"unmatched_command_text"`
}

func projectGitHubTriggerSettingsPath(projectID string) string {
	return "/api/v1/projects/" + url.PathEscape(projectID) + "/trigger-sources/github"
}

// GetGitHubTriggerSettings retrieves the project's GitHub trigger source
// settings, readiness, and repository routing status.
func (s *projectService) GetGitHubTriggerSettings(ctx context.Context, projectID string) (*ProjectGitHubTriggerSettings, error) {
	if projectID == "" {
		return nil, errors.New("project ID is required")
	}
	resp, err := s.c.get(ctx, projectGitHubTriggerSettingsPath(projectID), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectGitHubTriggerSettings](resp)
}

// UpdateGitHubTriggerSettings updates the project's GitHub trigger source
// settings.
func (s *projectService) UpdateGitHubTriggerSettings(ctx context.Context, projectID string, req *UpdateProjectGitHubTriggerSettingsRequest) (*ProjectGitHubTriggerSettings, error) {
	if projectID == "" {
		return nil, errors.New("project ID is required")
	}
	if req == nil {
		return nil, errors.New("github trigger settings update request is required")
	}
	resp, err := s.c.put(ctx, projectGitHubTriggerSettingsPath(projectID), req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectGitHubTriggerSettings](resp)
}

// ProjectJiraTriggerSettings is the response payload for
// GET/PUT /api/v1/projects/{id}/trigger-sources/jira.
type ProjectJiraTriggerSettings struct {
	TriggersEnabled bool     `json:"triggers_enabled"`
	Linked          bool     `json:"linked"`
	Warnings        []string `json:"warnings,omitempty"`
}

// UpdateProjectJiraTriggerSettingsRequest is the request body for
// PUT /api/v1/projects/{id}/trigger-sources/jira.
type UpdateProjectJiraTriggerSettingsRequest struct {
	TriggersEnabled *bool `json:"triggers_enabled"`
}

func projectJiraTriggerSettingsPath(projectID string) string {
	return "/api/v1/projects/" + url.PathEscape(projectID) + "/trigger-sources/jira"
}

// GetJiraTriggerSettings retrieves the project's Jira trigger source settings
// and readiness warnings.
func (s *projectService) GetJiraTriggerSettings(ctx context.Context, projectID string) (*ProjectJiraTriggerSettings, error) {
	if projectID == "" {
		return nil, errors.New("project ID is required")
	}
	resp, err := s.c.get(ctx, projectJiraTriggerSettingsPath(projectID), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectJiraTriggerSettings](resp)
}

// UpdateJiraTriggerSettings updates the project's Jira trigger source settings.
func (s *projectService) UpdateJiraTriggerSettings(ctx context.Context, projectID string, req *UpdateProjectJiraTriggerSettingsRequest) (*ProjectJiraTriggerSettings, error) {
	if projectID == "" {
		return nil, errors.New("project ID is required")
	}
	if req == nil {
		return nil, errors.New("jira trigger settings update request is required")
	}
	resp, err := s.c.put(ctx, projectJiraTriggerSettingsPath(projectID), req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectJiraTriggerSettings](resp)
}

// SharedDirEntry represents a project shared directory returned by
// GET /api/v1/projects/{id}/shared-dirs.
type SharedDirEntry struct {
	Name        string `json:"name"`
	ReadOnly    bool   `json:"read_only,omitempty"`
	InWorkspace bool   `json:"in_workspace,omitempty"`
	Target      string `json:"target,omitempty"`
}

type listSharedDirsResponse struct {
	SharedDirs []SharedDirEntry `json:"sharedDirs"`
}

// ListSharedDirs returns the shared directories declared on projectID.
func (s *projectService) ListSharedDirs(ctx context.Context, projectID string) ([]SharedDirEntry, error) {
	if projectID == "" {
		return nil, errors.New("project ID is required")
	}
	resp, err := s.c.get(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/shared-dirs", nil)
	if err != nil {
		return nil, err
	}
	decoded, err := apiclient.DecodeRequired[listSharedDirsResponse](resp)
	if err != nil {
		return nil, err
	}
	if decoded.SharedDirs == nil {
		return []SharedDirEntry{}, nil
	}
	return decoded.SharedDirs, nil
}
