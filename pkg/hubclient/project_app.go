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
	Kind    string `json:"kind"`
	Slug    string `json:"slug"`
	AppSlug string `json:"appSlug,omitempty"`
	Op      string `json:"op"`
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

// ProjectAppSyncResponse is the JSON response for POST /api/v1/projects/{id}/app/sync.
type ProjectAppSyncResponse struct {
	DryRun         bool                   `json:"dryRun,omitempty"`
	Unchanged      bool                   `json:"unchanged,omitempty"`
	SnapshotDigest string                 `json:"snapshotDigest"`
	SourceCommit   string                 `json:"sourceCommit,omitempty"`
	Plan           *ProjectAppUpgradePlan `json:"plan"`
	Binding        *ProjectAppBinding     `json:"binding,omitempty"`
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
