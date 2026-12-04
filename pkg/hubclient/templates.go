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
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

// TemplateService handles template operations.
type TemplateService interface {
	// List returns templates matching the filter criteria.
	List(ctx context.Context, opts *ListTemplatesOptions) (*ListTemplatesResponse, error)

	// Get returns a single template by ID.
	Get(ctx context.Context, templateID string) (*Template, error)

	// Create creates a new template.
	Create(ctx context.Context, req *CreateTemplateRequest) (*CreateTemplateResponse, error)

	// Delete removes a template.
	Delete(ctx context.Context, templateID string) error

	// Clone creates a copy of a template.
	Clone(ctx context.Context, templateID string, req *CloneTemplateRequest) (*Template, error)

	// Reimport refreshes a template from its stored source URL, or from
	// sourceURL when it is non-empty (which then becomes the stored source).
	Reimport(ctx context.Context, templateID string, sourceURL string) (*ReimportTemplateResponse, error)

	// ImportResources imports resources (templates) from a remote URL on the Hub.
	ImportResources(ctx context.Context, req *ImportResourcesRequest) (*ImportResourcesResponse, error)

	// DiscoverResources discovers resources at a remote URL on the Hub without importing them.
	DiscoverResources(ctx context.Context, req *DiscoverResourcesRequest) (*DiscoverResourcesResponse, error)

	// RequestUploadURLs requests signed URLs for uploading template files.
	RequestUploadURLs(ctx context.Context, templateID string, files []FileUploadRequest) (*UploadResponse, error)

	// Finalize finalizes a template after file upload.
	// expectedContentHash, when non-empty, is the content hash the manifest
	// was diffed against; the Hub answers 409 template_conflict if the
	// template has changed since (see IsTemplateConflictError). uploadID,
	// when non-empty, is the UploadResponse.UploadID whose staged files the
	// finalize commits; empty when nothing was uploaded for it.
	Finalize(ctx context.Context, templateID string, manifest *TemplateManifest, expectedContentHash, uploadID string) (*Template, error)

	// RequestDownloadURLs requests signed URLs for downloading template files.
	RequestDownloadURLs(ctx context.Context, templateID string) (*DownloadResponse, error)

	// UploadFile uploads a file to the given signed URL.
	UploadFile(ctx context.Context, url string, method string, headers map[string]string, content io.Reader) error

	// DownloadFile downloads a file from the given signed URL.
	DownloadFile(ctx context.Context, url string) ([]byte, error)

	// Validate checks storage consistency for a template.
	Validate(ctx context.Context, templateID string) (*ValidationReport, error)
}

// templateService is the implementation of TemplateService.
type templateService struct {
	c              *client
	transferClient *transfer.Client
}

// ListTemplatesOptions configures template list filtering.
type ListTemplatesOptions struct {
	Name      string // Filter by exact template name
	Search    string // Full-text search on name/description
	Scope     string // Filter by scope (global, project, user)
	ProjectID string // Filter by project
	Harness   string // Filter by harness type
	Status    string // Filter by status (active, archived)
	Page      apiclient.PageOptions
}

// ListTemplatesResponse is the response from listing templates.
type ListTemplatesResponse struct {
	Templates []Template
	Page      apiclient.PageResult
}

// CreateTemplateRequest is the request for creating a template.
// A template's job config comes from its scion-agent.yaml; the Hub refuses
// a create body that carries config or image (ptone/scion#4223).
type CreateTemplateRequest struct {
	Name      string `json:"name"`
	Harness   string `json:"harness,omitempty"`
	Scope     string `json:"scope"`
	ProjectID string `json:"projectId,omitempty"`
}

// ReimportTemplateRequest is the request body for reimporting a template.
type ReimportTemplateRequest struct {
	SourceURL string `json:"sourceUrl,omitempty"`
}

// ReimportTemplateFailure names a template that failed to reimport and why.
type ReimportTemplateFailure struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// ReimportStatusNotRefreshed is returned in ReimportTemplateResponse.Status
// when a transient rate limit prevents refreshing a template and its prior
// stored commit is kept.
const ReimportStatusNotRefreshed = "not_refreshed"

// ReimportTemplateResponse is the response from reimporting a template.
type ReimportTemplateResponse struct {
	Templates         []string                  `json:"templates"`
	Count             int                       `json:"count"`
	Failed            []ReimportTemplateFailure `json:"failed,omitempty"`
	Status            string                    `json:"status,omitempty"`
	Reason            string                    `json:"reason,omitempty"`
	KeptCommit        string                    `json:"keptCommit,omitempty"`
	RetryAfterSeconds int64                     `json:"retryAfterSeconds,omitempty"`
}

// NotRefreshed reports whether the Hub kept the template's prior commit
// because a transient rate limit prevented refreshing it.
func (r *ReimportTemplateResponse) NotRefreshed() bool {
	return r != nil && r.Status == ReimportStatusNotRefreshed
}

// CloneTemplateRequest is the request for cloning a template.
type CloneTemplateRequest struct {
	Name      string `json:"name"`
	Scope     string `json:"scope"`
	ProjectID string `json:"projectId"`
}

// FileUploadRequest describes a file to upload.
type FileUploadRequest struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// CreateTemplateResponse is the response from creating a template.
type CreateTemplateResponse struct {
	Template    *Template       `json:"template"`
	UploadURLs  []UploadURLInfo `json:"uploadUrls,omitempty"`
	ManifestURL string          `json:"manifestUrl,omitempty"`
}

// UploadURLInfo contains a signed URL for uploading a file.
type UploadURLInfo struct {
	Path    string            `json:"path"`
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers,omitempty"`
	Expires time.Time         `json:"expires"`
}

// UploadResponse is the response containing signed upload URLs.
type UploadResponse struct {
	UploadURLs  []UploadURLInfo `json:"uploadUrls"`
	ManifestURL string          `json:"manifestUrl,omitempty"`
	// UploadID names the staging directory a template's or
	// harness-config's upload URLs write to. The Hub accepts it back in
	// FinalizeRequest.UploadID or HarnessConfigFinalizeRequest.UploadID
	// (ptone/scion#4221, ptone/scion#4219).
	UploadID string `json:"uploadId,omitempty"`
}

// FinalizeRequest is the request body for finalizing a template upload.
type FinalizeRequest struct {
	Manifest *TemplateManifest `json:"manifest"`
	// ExpectedContentHash is the template content hash the client diffed
	// its upload against. When set, the Hub refuses the finalize with 409
	// template_conflict if the template has changed since (ptone/scion#4221).
	ExpectedContentHash string `json:"expectedContentHash,omitempty"`
	// UploadID, when set, is the UploadResponse.UploadID whose staged files
	// this finalize commits. Without it the Hub matches staged files to the
	// manifest by hash (ptone/scion#4221).
	UploadID string `json:"uploadId,omitempty"`
}

// TemplateManifest is the manifest of uploaded template files.
type TemplateManifest struct {
	Version string         `json:"version"`
	Harness string         `json:"harness,omitempty"`
	Files   []TemplateFile `json:"files"`
}

// DownloadResponse contains signed URLs for downloading template files.
type DownloadResponse struct {
	ManifestURL string            `json:"manifestUrl,omitempty"`
	Files       []DownloadURLInfo `json:"files"`
	Expires     time.Time         `json:"expires"`
	// ContentHash is the content hash of the template or harness-config
	// version the URLs were signed for. Hubs before ptone/scion#4221
	// (templates) or ptone/scion#4219 (harness-configs) do not send it.
	ContentHash string `json:"contentHash,omitempty"`
}

// DownloadURLInfo contains info for downloading a file.
type DownloadURLInfo struct {
	Path string `json:"path"`
	URL  string `json:"url"`
	Size int64  `json:"size"`
	Hash string `json:"hash,omitempty"`
	// Mode is the file's normalised mode, "0755" (executable) or "0644"
	// (ptone/scion#5652). Hubs before that do not send it: treat a missing
	// mode as "0644" (transfer.NormalizeMode does).
	Mode string `json:"mode,omitempty"`
}

// ValidationReport is the result of validating a resource's storage consistency.
type ValidationReport struct {
	ResourceKind string            `json:"resourceKind"`
	Name         string            `json:"name"`
	Scope        string            `json:"scope"`
	Status       string            `json:"status"`
	Issues       []ValidationIssue `json:"issues"`
}

// ValidationIssue describes a single storage consistency problem.
type ValidationIssue struct {
	Kind    string `json:"kind"`
	File    string `json:"file,omitempty"`
	Message string `json:"message"`
}

// List returns templates matching the filter criteria.
func (s *templateService) List(ctx context.Context, opts *ListTemplatesOptions) (*ListTemplatesResponse, error) {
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
		if opts.ProjectID != "" {
			query.Set("projectId", opts.ProjectID)
		}
		if opts.Harness != "" {
			query.Set("harness", opts.Harness)
		}
		if opts.Status != "" {
			query.Set("status", opts.Status)
		}
		opts.Page.ToQuery(query)
	}

	resp, err := s.c.getWithQuery(ctx, "/api/v1/templates", query, nil)
	if err != nil {
		return nil, err
	}

	type listResponse struct {
		Templates  []Template `json:"templates"`
		NextCursor string     `json:"nextCursor,omitempty"`
		TotalCount int        `json:"totalCount,omitempty"`
	}

	result, err := apiclient.DecodeRequired[listResponse](resp)
	if err != nil {
		return nil, err
	}

	return &ListTemplatesResponse{
		Templates: result.Templates,
		Page: apiclient.PageResult{
			NextCursor: result.NextCursor,
			TotalCount: result.TotalCount,
		},
	}, nil
}

type templateAgentIDCtxKey struct{}

// WithTemplateAgentID attaches the Hub agent UUID to ctx so broker template
// reads (Get and RequestDownloadURLs) include ?agentId=<id> in the signed
// request for agent-bound user-scoped template authorization (ptone/scion#5770).
func WithTemplateAgentID(ctx context.Context, agentID string) context.Context {
	if agentID == "" {
		return ctx
	}
	return context.WithValue(ctx, templateAgentIDCtxKey{}, agentID)
}

func templateAgentIDQuerySuffix(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	agentID, _ := ctx.Value(templateAgentIDCtxKey{}).(string)
	if agentID == "" {
		return ""
	}
	return "?" + api.AgentIDQueryParam + "=" + url.QueryEscape(agentID)
}

// Get returns a single template by ID.
func (s *templateService) Get(ctx context.Context, templateID string) (*Template, error) {
	resp, err := s.c.get(ctx, "/api/v1/templates/"+url.PathEscape(templateID)+templateAgentIDQuerySuffix(ctx), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[Template](resp)
}

// Create creates a new template.
func (s *templateService) Create(ctx context.Context, req *CreateTemplateRequest) (*CreateTemplateResponse, error) {
	resp, err := s.c.post(ctx, "/api/v1/templates", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[CreateTemplateResponse](resp)
}

// Delete removes a template.
func (s *templateService) Delete(ctx context.Context, templateID string) error {
	resp, err := s.c.delete(ctx, "/api/v1/templates/"+url.PathEscape(templateID), nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

// Clone creates a copy of a template.
func (s *templateService) Clone(ctx context.Context, templateID string, req *CloneTemplateRequest) (*Template, error) {
	resp, err := s.c.post(ctx, "/api/v1/templates/"+url.PathEscape(templateID)+"/clone", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[Template](resp)
}

// Reimport refreshes a template from its stored source URL, or from sourceURL
// when it is non-empty.
func (s *templateService) Reimport(ctx context.Context, templateID string, sourceURL string) (*ReimportTemplateResponse, error) {
	req := ReimportTemplateRequest{SourceURL: sourceURL}
	resp, err := s.c.post(ctx, "/api/v1/templates/"+url.PathEscape(templateID)+"/reimport", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ReimportTemplateResponse](resp)
}

// RequestUploadURLs requests signed URLs for uploading template files.
func (s *templateService) RequestUploadURLs(ctx context.Context, templateID string, files []FileUploadRequest) (*UploadResponse, error) {
	req := struct {
		Files []FileUploadRequest `json:"files"`
	}{
		Files: files,
	}
	resp, err := s.c.post(ctx, "/api/v1/templates/"+url.PathEscape(templateID)+"/upload", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[UploadResponse](resp)
}

// Finalize finalizes a template after file upload.
func (s *templateService) Finalize(ctx context.Context, templateID string, manifest *TemplateManifest, expectedContentHash, uploadID string) (*Template, error) {
	req := FinalizeRequest{
		Manifest:            manifest,
		ExpectedContentHash: expectedContentHash,
		UploadID:            uploadID,
	}
	resp, err := s.c.post(ctx, "/api/v1/templates/"+url.PathEscape(templateID)+"/finalize", req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[Template](resp)
}

// RequestDownloadURLs requests signed URLs for downloading template files.
func (s *templateService) RequestDownloadURLs(ctx context.Context, templateID string) (*DownloadResponse, error) {
	resp, err := s.c.get(ctx, "/api/v1/templates/"+url.PathEscape(templateID)+"/download"+templateAgentIDQuerySuffix(ctx), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[DownloadResponse](resp)
}

// Validate checks storage consistency for a template.
func (s *templateService) Validate(ctx context.Context, templateID string) (*ValidationReport, error) {
	resp, err := s.c.get(ctx, "/api/v1/templates/"+url.PathEscape(templateID)+"/validate", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ValidationReport](resp)
}

// UploadFile uploads a file to the given signed URL.
// For local storage (file:// URLs), this writes directly to the filesystem.
// Delegates to transfer.Client.
func (s *templateService) UploadFile(ctx context.Context, signedURL string, method string, headers map[string]string, content io.Reader) error {
	client := s.getTransferClient()
	return client.UploadFileWithMethod(ctx, signedURL, method, headers, content)
}

// DownloadFile downloads a file from the given signed URL.
// For local storage (file:// URLs), this reads directly from the filesystem.
// Delegates to transfer.Client.
func (s *templateService) DownloadFile(ctx context.Context, signedURL string) ([]byte, error) {
	client := s.getTransferClient()
	return client.DownloadFile(ctx, signedURL)
}

// getTransferClient returns the transfer client, creating one if necessary.
// Uses an authenticated HTTP client so that proxy URLs (HTTP URLs returned
// instead of file:// URLs for local storage) carry proper auth headers.
func (s *templateService) getTransferClient() *transfer.Client {
	if s.transferClient == nil {
		s.transferClient = transfer.NewClient(s.c.transport.AuthenticatedHTTPClient())
	}
	return s.transferClient
}

// TemplateConflictErrorCode is the error code of a template finalize refused
// because another commit changed the template first (HTTP 409).
const TemplateConflictErrorCode = "template_conflict"

// IsTemplateConflictError reports whether err is the Hub refusing a template
// commit because the template changed since the client read it.
func IsTemplateConflictError(err error) bool {
	var apiErr *apiclient.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict && apiErr.Code == TemplateConflictErrorCode
}
