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

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// ProjectBundleMetadataOverride holds optional metadata overrides for export.
type ProjectBundleMetadataOverride struct {
	Name        string   `json:"name,omitempty"`
	DisplayName string   `json:"displayName,omitempty"`
	Version     string   `json:"version,omitempty"`
	Description string   `json:"description,omitempty"`
	License     string   `json:"license,omitempty"`
	Homepage    string   `json:"homepage,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

// ExportProjectBundleRequest is the request body for POST /api/v1/projects/{id}/export.
type ExportProjectBundleRequest struct {
	Metadata *ProjectBundleMetadataOverride `json:"metadata,omitempty"`
}

// ExportProjectBundleResult holds the downloaded bundle archive and headers.
type ExportProjectBundleResult struct {
	Data     []byte
	Digest   string
	Filename string
}

// ImportProjectBundleRequest is the JSON request part for POST /api/v1/projects/import.
type ImportProjectBundleRequest struct {
	DryRun         bool   `json:"dryRun,omitempty"`
	Name           string `json:"name,omitempty"`
	Slug           string `json:"slug,omitempty"`
	ExpectedDigest string `json:"expectedDigest,omitempty"`
}

// ImportProjectBundleManifestSummary is the manifest summary in an import plan.
type ImportProjectBundleManifestSummary struct {
	APIVersion    string `json:"apiVersion"`
	Name          string `json:"name"`
	DisplayName   string `json:"displayName,omitempty"`
	Version       string `json:"version,omitempty"`
	Description   string `json:"description,omitempty"`
	TemplateCount int    `json:"templateCount"`
}

// ImportProjectBundleItem describes one item in an import plan.
type ImportProjectBundleItem struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Slug        string `json:"slug"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	FileCount   int    `json:"fileCount,omitempty"`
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
	Digest     string                             `json:"digest"`
	Name       string                             `json:"name"`
	Slug       string                             `json:"slug"`
	Manifest   ImportProjectBundleManifestSummary `json:"manifest"`
	Readme     string                             `json:"readme,omitempty"`
	Items      []ImportProjectBundleItem          `json:"items"`
	Conflicts  []ImportProjectBundleConflict      `json:"conflicts,omitempty"`
	Warnings   []string                           `json:"warnings,omitempty"`
	Violations []ImportProjectBundleViolation     `json:"violations,omitempty"`
}

// ImportProjectBundleResponse is returned on 201 Created for a real import.
type ImportProjectBundleResponse struct {
	Project  *Project `json:"project"`
	Digest   string   `json:"digest"`
	Warnings []string `json:"warnings,omitempty"`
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
		Data:     data,
		Digest:   resp.Header.Get("X-Scion-Bundle-Digest"),
		Filename: filename,
	}, nil
}

// ImportDryRun sends a multipart bundle upload with dryRun=true to preview the import.
func (s *projectService) ImportDryRun(ctx context.Context, req ImportProjectBundleRequest, bundle io.Reader) (*ImportProjectBundlePlan, error) {
	req.DryRun = true
	resp, err := s.doImportMultipart(ctx, req, bundle)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ImportProjectBundlePlan](resp)
}

// Import sends a multipart bundle upload with dryRun=false to create the project.
func (s *projectService) Import(ctx context.Context, req ImportProjectBundleRequest, bundle io.Reader) (*ImportProjectBundleResponse, error) {
	req.DryRun = false
	resp, err := s.doImportMultipart(ctx, req, bundle)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ImportProjectBundleResponse](resp)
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
