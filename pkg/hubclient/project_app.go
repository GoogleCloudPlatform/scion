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
	"net/url"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// ProjectAppSyncRequest is the JSON request body for
// POST /api/v1/projects/{id}/app/sync (workstation editable mode).
type ProjectAppSyncRequest struct {
	DryRun                       bool              `json:"dryRun,omitempty"`
	ExpectedRevision             int64             `json:"expectedRevision,omitempty"`
	ExpectedDigest               string            `json:"expectedDigest,omitempty"`
	AcknowledgeExecutableContent bool              `json:"acknowledgeExecutableContent,omitempty"`
	Resolutions                  map[string]string `json:"resolutions,omitempty"`
}

// ProjectAppSnapshotRef identifies a source or target snapshot in an upgrade/sync plan.
type ProjectAppSnapshotRef struct {
	Digest  string `json:"digest"`
	Commit  string `json:"commit,omitempty"`
	Version string `json:"version,omitempty"`
}

// ProjectAppItemChange describes one control-plane item diff between snapshots.
type ProjectAppItemChange struct {
	Kind       string `json:"kind"`
	Slug       string `json:"slug"`
	AppSlug    string `json:"appSlug,omitempty"`
	Op         string `json:"op"`
	Resolution string `json:"resolution,omitempty"`
}

// ProjectAppExecChange describes an executable content change requiring acknowledgement.
type ProjectAppExecChange struct {
	Kind      string `json:"kind"`
	Target    string `json:"target"`
	Op        string `json:"op"`
	Summary   string `json:"summary"`
	HasBinary bool   `json:"hasBinary,omitempty"`
}

// ProjectAppSettingMerge describes the three-way merge outcome for one setting or env var.
type ProjectAppSettingMerge struct {
	Key        string `json:"key"`
	OldDefault string `json:"oldDefault,omitempty"`
	NewDefault string `json:"newDefault,omitempty"`
	Current    string `json:"current,omitempty"`
	Outcome    string `json:"outcome"`
	Effective  string `json:"effective,omitempty"`
	Resolution string `json:"resolution,omitempty"`
}

// ProjectAppUpgradePlan is the diff and validation plan returned by app upgrade,
// rollback, and sync endpoints.
type ProjectAppUpgradePlan struct {
	From              ProjectAppSnapshotRef              `json:"from"`
	To                ProjectAppSnapshotRef              `json:"to"`
	Items             []ProjectAppItemChange             `json:"items"`
	ExecutableChanges []ProjectAppExecChange             `json:"executableChanges,omitempty"`
	Settings          []ProjectAppSettingMerge           `json:"settings,omitempty"`
	EnvValues         []ProjectAppSettingMerge           `json:"envValues,omitempty"`
	NewRequirements   []ImportProjectBundleChecklistItem `json:"newRequirements,omitempty"`
	Conflicts         []ImportProjectBundleConflict      `json:"conflicts,omitempty"`
	Violations        []ImportProjectBundleViolation     `json:"violations,omitempty"`
	Warnings          []string                           `json:"warnings,omitempty"`
	Shadowed          []string                           `json:"shadowed,omitempty"`
	AffectedAgents    []string                           `json:"affectedAgents,omitempty"`
}

// ProjectAppAttachRequest is the JSON request body for
// POST /api/v1/projects/{id}/app/attach.
type ProjectAppAttachRequest struct {
	SourceURL                    string            `json:"sourceUrl"`
	SourceKind                   string            `json:"sourceKind,omitempty"`
	Ref                          string            `json:"ref,omitempty"`
	SubPath                      string            `json:"subPath,omitempty"`
	DryRun                       bool              `json:"dryRun,omitempty"`
	ExpectedDigest               string            `json:"expectedDigest,omitempty"`
	ExpectedSourceCommit         string            `json:"expectedSourceCommit,omitempty"`
	AcknowledgeExecutableContent bool              `json:"acknowledgeExecutableContent,omitempty"`
	Resolutions                  map[string]string `json:"resolutions,omitempty"`
}

// ProjectAppUpgradeRequest is the JSON request body for
// POST /api/v1/projects/{id}/app/upgrade.
type ProjectAppUpgradeRequest struct {
	Ref                          string            `json:"ref,omitempty"`
	DryRun                       bool              `json:"dryRun,omitempty"`
	ExpectedRevision             int64             `json:"expectedRevision,omitempty"`
	ExpectedDigest               string            `json:"expectedDigest,omitempty"`
	AcknowledgeExecutableContent bool              `json:"acknowledgeExecutableContent,omitempty"`
	Resolutions                  map[string]string `json:"resolutions,omitempty"`
}

// ProjectAppRollbackRequest is the JSON request body for
// POST /api/v1/projects/{id}/app/rollback.
type ProjectAppRollbackRequest struct {
	ToDigest                     string `json:"toDigest,omitempty"`
	DryRun                       bool   `json:"dryRun,omitempty"`
	ExpectedRevision             int64  `json:"expectedRevision,omitempty"`
	AcknowledgeExecutableContent bool   `json:"acknowledgeExecutableContent,omitempty"`
}

// ProjectAppDetachRequest is the JSON request body for
// POST /api/v1/projects/{id}/app/detach.
type ProjectAppDetachRequest struct {
	ExpectedRevision int64 `json:"expectedRevision,omitempty"`
}

// ProjectAppDetachResponse is the JSON response for
// POST /api/v1/projects/{id}/app/detach.
type ProjectAppDetachResponse struct {
	Detached  bool   `json:"detached"`
	ProjectID string `json:"projectId"`
}

// ProjectAppUpgradeResponse is the JSON response for upgrade and rollback.
type ProjectAppUpgradeResponse = ProjectAppSyncResponse

// ProjectAppSyncResponse is the JSON response for POST /api/v1/projects/{id}/app/sync.
type ProjectAppSyncResponse struct {
	DryRun         bool                   `json:"dryRun,omitempty"`
	Unchanged      bool                   `json:"unchanged,omitempty"`
	SnapshotDigest string                 `json:"snapshotDigest"`
	SourceCommit   string                 `json:"sourceCommit,omitempty"`
	Plan           *ProjectAppUpgradePlan `json:"plan"`
	Binding        *ProjectAppBinding     `json:"binding,omitempty"`
}

// AttachApp previews or applies a late-bind attach of a Scion Application onto
// an existing unbound project via POST /api/v1/projects/{id}/app/attach.
func (s *projectService) AttachApp(ctx context.Context, projectID string, req *ProjectAppAttachRequest) (*ProjectAppUpgradeResponse, error) {
	if req == nil {
		req = &ProjectAppAttachRequest{}
	}
	resp, err := s.c.post(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/app/attach", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectAppUpgradeResponse](resp)
}

// UpgradeApp previews or applies an upgrade of the project's bound Scion
// Application via POST /api/v1/projects/{id}/app/upgrade.
func (s *projectService) UpgradeApp(ctx context.Context, projectID string, req *ProjectAppUpgradeRequest) (*ProjectAppUpgradeResponse, error) {
	if req == nil {
		req = &ProjectAppUpgradeRequest{}
	}
	resp, err := s.c.post(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/app/upgrade", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectAppUpgradeResponse](resp)
}

// RollbackApp previews or applies a rollback to a retained snapshot via
// POST /api/v1/projects/{id}/app/rollback.
func (s *projectService) RollbackApp(ctx context.Context, projectID string, req *ProjectAppRollbackRequest) (*ProjectAppUpgradeResponse, error) {
	if req == nil {
		req = &ProjectAppRollbackRequest{}
	}
	resp, err := s.c.post(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/app/rollback", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectAppUpgradeResponse](resp)
}

// DetachApp detaches the bound Scion Application from projectID via
// POST /api/v1/projects/{id}/app/detach.
func (s *projectService) DetachApp(ctx context.Context, projectID string, req *ProjectAppDetachRequest) (*ProjectAppDetachResponse, error) {
	if req == nil {
		req = &ProjectAppDetachRequest{}
	}
	resp, err := s.c.post(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/app/detach", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectAppDetachResponse](resp)
}

// SyncApp re-snapshots a workstation-local (source_kind=local) Scion Application
// from disk via POST /api/v1/projects/{id}/app/sync.
func (s *projectService) SyncApp(ctx context.Context, projectID string, req *ProjectAppSyncRequest) (*ProjectAppSyncResponse, error) {
	if req == nil {
		req = &ProjectAppSyncRequest{}
	}
	resp, err := s.c.post(ctx, "/api/v1/projects/"+url.PathEscape(projectID)+"/app/sync", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectAppSyncResponse](resp)
}
