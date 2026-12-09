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
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

// HarnessConfigService handles harness config operations.
type HarnessConfigService interface {
	// List returns harness configs matching the filter criteria.
	List(ctx context.Context, opts *ListHarnessConfigsOptions) (*ListHarnessConfigsResponse, error)

	// Get returns a single harness config by ID.
	Get(ctx context.Context, id string) (*HarnessConfig, error)

	// Create creates a new harness config.
	Create(ctx context.Context, req *CreateHarnessConfigRequest) (*CreateHarnessConfigResponse, error)

	// Update updates a harness config.
	Update(ctx context.Context, id string, req *UpdateHarnessConfigRequest) (*HarnessConfig, error)

	// Delete removes a harness config.
	Delete(ctx context.Context, id string) error

	// RequestUploadURLs requests signed URLs for uploading harness config files.
	RequestUploadURLs(ctx context.Context, id string, files []FileUploadRequest) (*UploadResponse, error)

	// Finalize finalizes a harness config after file upload. A non-empty
	// sourceURL is recorded as the config's source URL; an empty one leaves
	// the stored source URL unchanged. uploadID, when non-empty, is the
	// UploadResponse.UploadID whose staged files the finalize commits; an
	// empty one makes the Hub match staged files to the manifest by hash
	// (ptone/scion#4219).
	Finalize(ctx context.Context, id string, manifest *HarnessConfigManifest, sourceURL, uploadID string) (*HarnessConfig, error)

	// RequestDownloadURLs requests signed URLs for downloading harness config files.
	RequestDownloadURLs(ctx context.Context, id string) (*DownloadResponse, error)

	// UploadFile uploads a file to the given signed URL.
	UploadFile(ctx context.Context, url string, method string, headers map[string]string, content io.Reader) error

	// DownloadFile downloads a file from the given signed URL.
	DownloadFile(ctx context.Context, url string) ([]byte, error)

	// UploadFilesMultipart uploads harness config files through the Hub API.
	// files are entries collected from the directory root is opened at; the
	// content sent for each is read with transfer.ReadCollectedFile, so only
	// bytes matching the collected size and hash are uploaded.
	UploadFilesMultipart(ctx context.Context, id string, root *os.Root, files []FileInfo) error

	// ReadFile reads a harness config file through the Hub API.
	ReadFile(ctx context.Context, id, filePath string) ([]byte, error)

	// Reimport re-imports a harness config from its stored source URL or an override.
	Reimport(ctx context.Context, id string, sourceURL string) (*ReimportHarnessConfigResponse, error)

	// Validate checks storage consistency for a harness config.
	Validate(ctx context.Context, id string) (*ValidationReport, error)
}

// harnessConfigService is the implementation of HarnessConfigService.
type harnessConfigService struct {
	c              *client
	transferClient *transfer.Client
}

// ListHarnessConfigsOptions configures harness config list filtering.
type ListHarnessConfigsOptions struct {
	Name    string
	Search  string
	Scope   string
	ScopeID string
	Harness string
	Status  string
	Page    apiclient.PageOptions
}

// ListHarnessConfigsResponse is the response from listing harness configs.
type ListHarnessConfigsResponse struct {
	HarnessConfigs []HarnessConfig
	Page           apiclient.PageResult
}

// CreateHarnessConfigRequest is the request for creating a harness config.
type CreateHarnessConfigRequest struct {
	Name        string              `json:"name"`
	Slug        string              `json:"slug,omitempty"`
	DisplayName string              `json:"displayName,omitempty"`
	Description string              `json:"description,omitempty"`
	Harness     string              `json:"harness"`
	Scope       string              `json:"scope"`
	ScopeID     string              `json:"scopeId,omitempty"`
	Config      *HarnessConfigData  `json:"config,omitempty"`
	Files       []FileUploadRequest `json:"files,omitempty"`
}

// CreateHarnessConfigResponse is the response from creating a harness config.
type CreateHarnessConfigResponse struct {
	HarnessConfig *HarnessConfig  `json:"harnessConfig"`
	UploadURLs    []UploadURLInfo `json:"uploadUrls,omitempty"`
	ManifestURL   string          `json:"manifestUrl,omitempty"`
	// UploadID names the staging directory the upload URLs write to; send
	// it back in the finalize request (ptone/scion#4219).
	UploadID string `json:"uploadId,omitempty"`
}

// UpdateHarnessConfigRequest is the request for updating a harness config.
type UpdateHarnessConfigRequest struct {
	Name        string `json:"name,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`
}

// HarnessConfigManifest is the manifest of uploaded harness config files.
type HarnessConfigManifest struct {
	Version string         `json:"version"`
	Harness string         `json:"harness,omitempty"`
	Files   []TemplateFile `json:"files"`
}

// HarnessConfigFinalizeRequest is the request body for finalizing a harness config upload.
type HarnessConfigFinalizeRequest struct {
	Manifest *HarnessConfigManifest `json:"manifest"`
	// SourceURL optionally records where the uploaded files came from. When
	// empty, the Hub leaves the stored source URL unchanged.
	SourceURL string `json:"sourceUrl,omitempty"`
	// UploadID, when set, is the UploadResponse.UploadID whose staged files
	// this finalize commits. Without it the Hub matches staged files to the
	// manifest by hash (ptone/scion#4219).
	UploadID string `json:"uploadId,omitempty"`
}

// ReimportHarnessConfigRequest is the request body for reimporting a harness config.
type ReimportHarnessConfigRequest struct {
	SourceURL string `json:"sourceUrl,omitempty"`
}

// ReimportHarnessConfigResponse is the response from reimporting a harness config.
type ReimportHarnessConfigResponse struct {
	HarnessConfigs []string `json:"harnessConfigs"`
	Count          int      `json:"count"`
}

type harnessConfigFileContentResponse struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// List returns harness configs matching the filter criteria.
func (s *harnessConfigService) List(ctx context.Context, opts *ListHarnessConfigsOptions) (*ListHarnessConfigsResponse, error) {
	query := url.Values{}
	if opts != nil {
		if opts.Name != "" {
			query.Set("name", opts.Name)
		}
		if opts.Search != "" {
			query.Set("search", opts.Search)
		}
		if opts.Scope != "" {
			query.Set("scope", opts.Scope)
		}
		if opts.ScopeID != "" {
			query.Set("scopeId", opts.ScopeID)
		}
		if opts.Harness != "" {
			query.Set("harness", opts.Harness)
		}
		if opts.Status != "" {
			query.Set("status", opts.Status)
		}
		opts.Page.ToQuery(query)
	}

	resp, err := s.c.getWithQuery(ctx, "/api/v1/harness-configs", query, nil)
	if err != nil {
		return nil, err
	}

	type listResponse struct {
		HarnessConfigs []HarnessConfig `json:"harnessConfigs"`
		NextCursor     string          `json:"nextCursor,omitempty"`
		TotalCount     int             `json:"totalCount,omitempty"`
	}

	result, err := apiclient.DecodeRequired[listResponse](resp)
	if err != nil {
		return nil, err
	}

	return &ListHarnessConfigsResponse{
		HarnessConfigs: result.HarnessConfigs,
		Page: apiclient.PageResult{
			NextCursor: result.NextCursor,
			TotalCount: result.TotalCount,
		},
	}, nil
}

type harnessConfigAgentIDCtxKey struct{}

// WithHarnessConfigAgentID attaches the Hub agent UUID to ctx so broker
// harness-config reads (Get and RequestDownloadURLs) include ?agentId=<id> in
// the signed request for agent-bound user-scoped harness-config authorization
// (ptone/scion#5775).
func WithHarnessConfigAgentID(ctx context.Context, agentID string) context.Context {
	if agentID == "" {
		return ctx
	}
	return context.WithValue(ctx, harnessConfigAgentIDCtxKey{}, agentID)
}

func harnessConfigAgentIDQuerySuffix(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	agentID, _ := ctx.Value(harnessConfigAgentIDCtxKey{}).(string)
	if agentID == "" {
		return ""
	}
	return "?" + api.AgentIDQueryParam + "=" + url.QueryEscape(agentID)
}

// Get returns a single harness config by ID.
func (s *harnessConfigService) Get(ctx context.Context, id string) (*HarnessConfig, error) {
	resp, err := s.c.get(ctx, "/api/v1/harness-configs/"+url.PathEscape(id)+harnessConfigAgentIDQuerySuffix(ctx), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[HarnessConfig](resp)
}

// Create creates a new harness config.
func (s *harnessConfigService) Create(ctx context.Context, req *CreateHarnessConfigRequest) (*CreateHarnessConfigResponse, error) {
	resp, err := s.c.post(ctx, "/api/v1/harness-configs", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[CreateHarnessConfigResponse](resp)
}

// Update updates a harness config.
func (s *harnessConfigService) Update(ctx context.Context, id string, req *UpdateHarnessConfigRequest) (*HarnessConfig, error) {
	resp, err := s.c.patch(ctx, "/api/v1/harness-configs/"+url.PathEscape(id), req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[HarnessConfig](resp)
}

// Delete removes a harness config.
func (s *harnessConfigService) Delete(ctx context.Context, id string) error {
	resp, err := s.c.delete(ctx, "/api/v1/harness-configs/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// RequestUploadURLs requests signed URLs for uploading harness config files.
func (s *harnessConfigService) RequestUploadURLs(ctx context.Context, id string, files []FileUploadRequest) (*UploadResponse, error) {
	req := struct {
		Files []FileUploadRequest `json:"files"`
	}{
		Files: files,
	}
	resp, err := s.c.post(ctx, "/api/v1/harness-configs/"+url.PathEscape(id)+"/upload", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[UploadResponse](resp)
}

// Finalize finalizes a harness config after file upload.
func (s *harnessConfigService) Finalize(ctx context.Context, id string, manifest *HarnessConfigManifest, sourceURL, uploadID string) (*HarnessConfig, error) {
	req := HarnessConfigFinalizeRequest{
		Manifest:  manifest,
		SourceURL: sourceURL,
		UploadID:  uploadID,
	}
	resp, err := s.c.post(ctx, "/api/v1/harness-configs/"+url.PathEscape(id)+"/finalize", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[HarnessConfig](resp)
}

// RequestDownloadURLs requests signed URLs for downloading harness config files.
func (s *harnessConfigService) RequestDownloadURLs(ctx context.Context, id string) (*DownloadResponse, error) {
	resp, err := s.c.get(ctx, "/api/v1/harness-configs/"+url.PathEscape(id)+"/download"+harnessConfigAgentIDQuerySuffix(ctx), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[DownloadResponse](resp)
}

// UploadFile uploads a file to the given signed URL.
func (s *harnessConfigService) UploadFile(ctx context.Context, signedURL string, method string, headers map[string]string, content io.Reader) error {
	client := s.getTransferClient()
	return client.UploadFileWithMethod(ctx, signedURL, method, headers, content)
}

// DownloadFile downloads a file from the given signed URL.
func (s *harnessConfigService) DownloadFile(ctx context.Context, signedURL string) ([]byte, error) {
	client := s.getTransferClient()
	return client.DownloadFile(ctx, signedURL)
}

// UploadFilesMultipart uploads harness config files through the Hub API.
// Every file is read and verified before the request is sent, so a file
// that changed after collection fails the upload with nothing sent.
func (s *harnessConfigService) UploadFilesMultipart(ctx context.Context, id string, root *os.Root, files []FileInfo) error {
	body, contentType, err := buildMultipartBody(root, files)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.c.transport.BaseURL+"/api/v1/harness-configs/"+url.PathEscape(id)+"/files", body)
	if err != nil {
		return fmt.Errorf("create multipart upload request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)

	resp, err := s.c.transport.Do(ctx, req)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// ReadFile reads a harness config file through the Hub API.
func (s *harnessConfigService) ReadFile(ctx context.Context, id, filePath string) ([]byte, error) {
	endpoint := "/api/v1/harness-configs/" + url.PathEscape(id) + "/files/" + escapePathSegments(filePath)
	resp, err := s.c.get(ctx, endpoint, nil)
	if err != nil {
		return nil, err
	}

	result, err := apiclient.DecodeRequired[harnessConfigFileContentResponse](resp)
	if err != nil {
		return nil, err
	}
	return []byte(result.Content), nil
}

// Reimport re-imports a harness config from its stored source URL or an override.
func (s *harnessConfigService) Reimport(ctx context.Context, id string, sourceURL string) (*ReimportHarnessConfigResponse, error) {
	req := ReimportHarnessConfigRequest{SourceURL: sourceURL}
	resp, err := s.c.post(ctx, "/api/v1/harness-configs/"+url.PathEscape(id)+"/reimport", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ReimportHarnessConfigResponse](resp)
}

// Validate checks storage consistency for a harness config.
func (s *harnessConfigService) Validate(ctx context.Context, id string) (*ValidationReport, error) {
	resp, err := s.c.get(ctx, "/api/v1/harness-configs/"+url.PathEscape(id)+"/validate", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ValidationReport](resp)
}

func (s *harnessConfigService) getTransferClient() *transfer.Client {
	if s.transferClient == nil {
		s.transferClient = transfer.NewClient(s.c.transport.AuthenticatedHTTPClient())
	}
	return s.transferClient
}

// buildMultipartBody returns a multipart body holding the verified content
// of each collected file, read through root, and its content type.
func buildMultipartBody(root *os.Root, files []FileInfo) (*bytes.Buffer, string, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, file := range files {
		if err := appendMultipartFile(writer, root, file); err != nil {
			return nil, "", err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", fmt.Errorf("finalize multipart body: %w", err)
	}
	return &body, writer.FormDataContentType(), nil
}

func appendMultipartFile(writer *multipart.Writer, root *os.Root, file FileInfo) error {
	data, err := transfer.ReadCollectedFile(root, file)
	if err != nil {
		return fmt.Errorf("read file for multipart upload: %w", err)
	}

	part, err := writer.CreateFormFile(file.Path, path.Base(file.Path))
	if err != nil {
		return fmt.Errorf("create multipart form file: %w", err)
	}

	if _, err := part.Write(data); err != nil {
		return fmt.Errorf("copy file into multipart body: %w", err)
	}

	return nil
}

func escapePathSegments(filePath string) string {
	parts := strings.Split(filePath, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}
