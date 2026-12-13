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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// ProjectBundleSelection controls which bundle items are included during
// export or import.
//
// Include is whitelist-only: when non-empty, ONLY the listed item IDs (minus
// Exclude) are selected and all other default-selected items (settings, env
// vars, workspace, etc.) are omitted. When Include is empty, all
// default-selected items minus Exclude are chosen. Unknown or excluded item
// IDs return HTTP 422.
type ProjectBundleSelection struct {
	Include []string `json:"include,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

// ProjectBundleAuthor is free-text author attribution in bundle metadata.
type ProjectBundleAuthor struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
}

// ProjectBundleMetadataOverride holds optional metadata overrides for export.
type ProjectBundleMetadataOverride struct {
	Name         string                `json:"name,omitempty"`
	DisplayName  string                `json:"displayName,omitempty"`
	Version      string                `json:"version,omitempty"`
	Description  string                `json:"description,omitempty"`
	Authors      []ProjectBundleAuthor `json:"authors,omitempty"`
	License      string                `json:"license,omitempty"`
	Homepage     string                `json:"homepage,omitempty"`
	Tags         []string              `json:"tags,omitempty"`
	Integrations []string              `json:"integrations,omitempty"`
}

// ProjectBundleRequirements lists advisory prerequisites declared by a bundle.
type ProjectBundleRequirements struct {
	MinScionVersion      string   `json:"minScionVersion,omitempty"`
	GlobalTemplates      []string `json:"globalTemplates,omitempty"`
	GlobalHarnessConfigs []string `json:"globalHarnessConfigs,omitempty"`
	Skills               []string `json:"skills,omitempty"`
	Profiles             []string `json:"profiles,omitempty"`
	Integrations         []string `json:"integrations,omitempty"`
}

// ExportProjectBundleInventoryItem describes one candidate item in an export inventory.
type ExportProjectBundleInventoryItem struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind"`
	Slug            string   `json:"slug"`
	Name            string   `json:"name,omitempty"`
	Description     string   `json:"description,omitempty"`
	Mode            string   `json:"mode"` // "full" | "declaration" | "excluded"
	DefaultSelected bool     `json:"defaultSelected"`
	Selected        bool     `json:"selected"`
	Reason          string   `json:"reason,omitempty"`
	Warnings        []string `json:"warnings,omitempty"`
	DependsOn       []string `json:"dependsOn,omitempty"`
	FileCount       int      `json:"fileCount,omitempty"`
}

// ExportProjectBundleMetadataDefaults holds default export metadata from the source project.
type ExportProjectBundleMetadataDefaults struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`
}

// ExportProjectBundleInventory is returned by GET /api/v1/projects/{id}/export-inventory.
type ExportProjectBundleInventory struct {
	Items            []ExportProjectBundleInventoryItem  `json:"items"`
	Requirements     *ProjectBundleRequirements          `json:"requirements,omitempty"`
	MetadataDefaults ExportProjectBundleMetadataDefaults `json:"metadataDefaults"`
	Warnings         []string                            `json:"warnings,omitempty"`
}

// ExportProjectBundleRequest is the request body for POST /api/v1/projects/{id}/export.
type ExportProjectBundleRequest struct {
	Metadata     *ProjectBundleMetadataOverride `json:"metadata,omitempty"`
	Selection    *ProjectBundleSelection        `json:"selection,omitempty"`
	ManifestOnly bool                           `json:"manifestOnly,omitempty"`
	AppMode      string                         `json:"appMode,omitempty"`
}

// ExportProjectBundleResult holds the downloaded bundle archive (or YAML
// manifest when ManifestOnly was requested) and response headers.
type ExportProjectBundleResult struct {
	Data        []byte
	Digest      string
	Filename    string
	ContentType string
}

// ImportProjectAppOptions configures binding a Scion Application during import.
type ImportProjectAppOptions struct {
	Bind       bool   `json:"bind,omitempty"`
	SourceKind string `json:"sourceKind,omitempty"`
}

// ImportProjectBundleRequest is the JSON request body (for sourceUrl) or
// multipart request part (for file upload) for POST /api/v1/projects/import.
type ImportProjectBundleRequest struct {
	DryRun                       bool                     `json:"dryRun,omitempty"`
	SourceURL                    string                   `json:"sourceUrl,omitempty"`
	Name                         string                   `json:"name,omitempty"`
	Slug                         string                   `json:"slug,omitempty"`
	AsTemplate                   bool                     `json:"asTemplate,omitempty"`
	GitRemote                    string                   `json:"gitRemote,omitempty"`
	WorkspaceMode                string                   `json:"workspaceMode,omitempty"`
	Selection                    *ProjectBundleSelection  `json:"selection,omitempty"`
	Resolutions                  map[string]string        `json:"resolutions,omitempty"`
	AcknowledgeExecutableContent bool                     `json:"acknowledgeExecutableContent,omitempty"`
	ExpectedDigest               string                   `json:"expectedDigest,omitempty"`
	ExpectedSourceCommit         string                   `json:"expectedSourceCommit,omitempty"`
	Application                  *ImportProjectAppOptions `json:"application,omitempty"`
}

// ImportProjectBundleManifestSummary is the manifest summary in an import plan.
type ImportProjectBundleManifestSummary struct {
	APIVersion          string                `json:"apiVersion"`
	Name                string                `json:"name"`
	DisplayName         string                `json:"displayName,omitempty"`
	Version             string                `json:"version,omitempty"`
	Description         string                `json:"description,omitempty"`
	Authors             []ProjectBundleAuthor `json:"authors,omitempty"`
	License             string                `json:"license,omitempty"`
	Homepage            string                `json:"homepage,omitempty"`
	Tags                []string              `json:"tags,omitempty"`
	TemplateCount       int                   `json:"templateCount"`
	HarnessConfigCount  int                   `json:"harnessConfigCount,omitempty"`
	SkillCount          int                   `json:"skillCount,omitempty"`
	SkillInjectionCount int                   `json:"skillInjectionCount,omitempty"`
	EnvVarCount         int                   `json:"envVarCount,omitempty"`
	RequiredSecretCount int                   `json:"requiredSecretCount,omitempty"`
	HasPreStartHook     bool                  `json:"hasPreStartHook,omitempty"`
}

// ImportProjectBundleWorkspaceSpec describes workspace settings in an import plan.
type ImportProjectBundleWorkspaceSpec struct {
	Mode          string `json:"mode,omitempty"`
	GitRemote     string `json:"gitRemote,omitempty"`
	DefaultBranch string `json:"defaultBranch,omitempty"`
}

// ImportProjectBundleProjectSpec describes portable project-level settings in an import plan.
type ImportProjectBundleProjectSpec struct {
	Workspace  *ImportProjectBundleWorkspaceSpec `json:"workspace,omitempty"`
	SharedDirs []api.SharedDir                   `json:"sharedDirs,omitempty"`
	Labels     map[string]string                 `json:"labels,omitempty"`
}

// ImportProjectBundleItem describes one item in an import plan.
type ImportProjectBundleItem struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Slug        string `json:"slug"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Mode        string `json:"mode,omitempty"`
	FileCount   int    `json:"fileCount,omitempty"`
}

// ImportProjectBundleAcknowledgement describes executable or instruction content
// requiring human acknowledgement before import.
type ImportProjectBundleAcknowledgement struct {
	ItemID      string   `json:"itemId"`
	Kind        string   `json:"kind"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Script      string   `json:"script,omitempty"`
	SHA256      string   `json:"sha256,omitempty"`
	Files       []string `json:"files,omitempty"`
}

// ImportProjectBundleChecklistItem describes one post-import setup step.
type ImportProjectBundleChecklistItem struct {
	Kind               string   `json:"kind"` // "secret", "env", "requirement"
	Key                string   `json:"key"`
	SecretType         string   `json:"secretType,omitempty"`
	Target             string   `json:"target,omitempty"`
	Description        string   `json:"description,omitempty"`
	AlternativeEnvKeys []string `json:"alternativeEnvKeys,omitempty"`
}

// ImportProjectBundleConflict describes a naming conflict on the target Hub.
type ImportProjectBundleConflict struct {
	ItemID  string   `json:"itemId"`
	Kind    string   `json:"kind"`
	Slug    string   `json:"slug"`
	Reason  string   `json:"reason"`
	Options []string `json:"options,omitempty"`
}

// ImportProjectBundleViolation describes a policy or validation violation.
type ImportProjectBundleViolation struct {
	ItemID  string `json:"itemId,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ImportProjectBundlePlan is returned by POST /api/v1/projects/import when dryRun=true.
type ImportProjectBundlePlan struct {
	Digest           string                               `json:"digest"`
	SnapshotDigest   string                               `json:"snapshotDigest,omitempty"`
	SourceCommit     string                               `json:"sourceCommit,omitempty"`
	Name             string                               `json:"name"`
	Slug             string                               `json:"slug"`
	Manifest         ImportProjectBundleManifestSummary   `json:"manifest"`
	Readme           string                               `json:"readme,omitempty"`
	Project          *ImportProjectBundleProjectSpec      `json:"project,omitempty"`
	Settings         map[string]any                       `json:"settings,omitempty"`
	Requirements     *ProjectBundleRequirements           `json:"requirements,omitempty"`
	Items            []ImportProjectBundleItem            `json:"items"`
	Acknowledgements []ImportProjectBundleAcknowledgement `json:"acknowledgements,omitempty"`
	Checklist        []ImportProjectBundleChecklistItem   `json:"checklist,omitempty"`
	Conflicts        []ImportProjectBundleConflict        `json:"conflicts,omitempty"`
	Warnings         []string                             `json:"warnings,omitempty"`
	Violations       []ImportProjectBundleViolation       `json:"violations,omitempty"`
}

// ImportProjectBundleResponse is returned on 201 Created for a real import.
type ImportProjectBundleResponse struct {
	Project        *Project                           `json:"project"`
	Digest         string                             `json:"digest"`
	SnapshotDigest string                             `json:"snapshotDigest,omitempty"`
	SourceCommit   string                             `json:"sourceCommit,omitempty"`
	AppBinding     *ProjectAppBinding                 `json:"appBinding,omitempty"`
	Checklist      []ImportProjectBundleChecklistItem `json:"checklist,omitempty"`
	Warnings       []string                           `json:"warnings,omitempty"`
}

// ImportProjectBundleChecklistResponse is returned by GET /api/v1/projects/{id}/import-checklist.
type ImportProjectBundleChecklistResponse struct {
	Checklist []ImportProjectBundleChecklistItem `json:"checklist"`
}

// ExportInventory inspects exportable and excluded items via
// GET /api/v1/projects/{id}/export-inventory.
func (s *projectService) ExportInventory(ctx context.Context, projectID string, sel *ProjectBundleSelection) (*ExportProjectBundleInventory, error) {
	u := s.c.transport.BaseURL + "/api/v1/projects/" + url.PathEscape(projectID) + "/export-inventory"
	if sel != nil && (len(sel.Include) > 0 || len(sel.Exclude) > 0) {
		q := url.Values{}
		for _, id := range sel.Include {
			q.Add("include", id)
		}
		for _, id := range sel.Exclude {
			q.Add("exclude", id)
		}
		u += "?" + q.Encode()
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("create export-inventory request: %w", err)
	}
	resp, err := s.c.transport.Do(ctx, httpReq)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ExportProjectBundleInventory](resp)
}

// Export downloads a project template bundle via POST /api/v1/projects/{id}/export.
func (s *projectService) Export(ctx context.Context, projectID string, req *ExportProjectBundleRequest) (*ExportProjectBundleResult, error) {
	var bodyReader io.Reader
	if req != nil {
		raw, err := json.Marshal(req)
		if err != nil {
			return nil, fmt.Errorf("marshal export request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.c.transport.BaseURL+"/api/v1/projects/"+url.PathEscape(projectID)+"/export", bodyReader)
	if err != nil {
		return nil, fmt.Errorf("create export request: %w", err)
	}
	if bodyReader != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	resp, err := s.c.transport.Do(ctx, httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= http.StatusBadRequest {
		return nil, apiclient.CheckResponse(resp)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read export bundle: %w", err)
	}

	var filename string
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, parseErr := mime.ParseMediaType(cd); parseErr == nil {
			filename = params["filename"]
		}
	}

	return &ExportProjectBundleResult{
		Data:        data,
		Digest:      resp.Header.Get("X-Scion-Bundle-Digest"),
		Filename:    filename,
		ContentType: resp.Header.Get("Content-Type"),
	}, nil
}

// ImportDryRun sends a bundle upload (multipart/form-data) or remote sourceUrl
// (application/json) with dryRun=true to preview the import.
func (s *projectService) ImportDryRun(ctx context.Context, req ImportProjectBundleRequest, bundle io.Reader) (*ImportProjectBundlePlan, error) {
	req.DryRun = true
	resp, err := s.doImport(ctx, req, bundle)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ImportProjectBundlePlan](resp)
}

// Import sends a bundle upload (multipart/form-data) or remote sourceUrl
// (application/json) with dryRun=false to create the project.
func (s *projectService) Import(ctx context.Context, req ImportProjectBundleRequest, bundle io.Reader) (*ImportProjectBundleResponse, error) {
	req.DryRun = false
	resp, err := s.doImport(ctx, req, bundle)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ImportProjectBundleResponse](resp)
}

func (s *projectService) doImport(ctx context.Context, req ImportProjectBundleRequest, bundle io.Reader) (*http.Response, error) {
	if req.SourceURL != "" {
		if bundle != nil {
			return nil, fmt.Errorf("cannot specify both sourceUrl and bundle upload")
		}
		return s.doImportJSON(ctx, req)
	}
	if bundle == nil {
		return nil, fmt.Errorf("bundle reader or sourceUrl is required")
	}
	return s.doImportMultipart(ctx, req, bundle)
}

func (s *projectService) doImportJSON(ctx context.Context, req ImportProjectBundleRequest) (*http.Response, error) {
	rawReq, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal import request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.c.transport.BaseURL+"/api/v1/projects/import", bytes.NewReader(rawReq))
	if err != nil {
		return nil, fmt.Errorf("create import request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	return s.c.transport.Do(ctx, httpReq)
}

// ImportChecklist retrieves the statelessly re-derived post-import setup
// checklist via GET /api/v1/projects/{id}/import-checklist.
func (s *projectService) ImportChecklist(ctx context.Context, projectID string) (*ImportProjectBundleChecklistResponse, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet,
		s.c.transport.BaseURL+"/api/v1/projects/"+url.PathEscape(projectID)+"/import-checklist", nil)
	if err != nil {
		return nil, fmt.Errorf("create import-checklist request: %w", err)
	}
	resp, err := s.c.transport.Do(ctx, httpReq)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ImportProjectBundleChecklistResponse](resp)
}

func (s *projectService) doImportMultipart(ctx context.Context, req ImportProjectBundleRequest, bundle io.Reader) (*http.Response, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	rawReq, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal import request: %w", err)
	}
	reqPart, err := mw.CreateFormField("request")
	if err != nil {
		return nil, fmt.Errorf("create request part: %w", err)
	}
	if _, err := reqPart.Write(rawReq); err != nil {
		return nil, fmt.Errorf("write request part: %w", err)
	}

	filePart, err := mw.CreateFormFile("bundle", "bundle.scion-project.tgz")
	if err != nil {
		return nil, fmt.Errorf("create bundle part: %w", err)
	}
	if _, err := io.Copy(filePart, bundle); err != nil {
		return nil, fmt.Errorf("copy bundle part: %w", err)
	}
	if err := mw.Close(); err != nil {
		return nil, fmt.Errorf("close multipart writer: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.c.transport.BaseURL+"/api/v1/projects/import", &body)
	if err != nil {
		return nil, fmt.Errorf("create import request: %w", err)
	}
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())

	return s.c.transport.Do(ctx, httpReq)
}
