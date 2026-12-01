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
	"net/url"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// ProjectGitSSHKey is the public metadata representation of a project's
// dedicated Git SSH key (GET/PUT /api/v1/projects/{id}/git/ssh-key).
// Private key bytes are never returned by the Hub.
type ProjectGitSSHKey struct {
	ProjectID        string     `json:"project_id"`
	PublicKey        string     `json:"public_key"`
	Fingerprint      string     `json:"fingerprint"`
	KeyType          string     `json:"key_type"`
	Version          int        `json:"version"`
	CreatedBy        string     `json:"created_by,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	RotatedAt        *time.Time `json:"rotated_at,omitempty"`
	KnownHosts       string     `json:"known_hosts,omitempty"`
	KnownHostsSource string     `json:"known_hosts_source,omitempty"`
}

// PutProjectGitSSHKeyRequest is the request body for PUT /api/v1/projects/{id}/git/ssh-key.
type PutProjectGitSSHKeyRequest struct {
	Generate        bool   `json:"generate,omitempty"`
	PrivateKey      string `json:"private_key,omitempty"`
	ExpectedVersion int    `json:"expected_version"`
}

// ProjectGitSSHKnownHosts is the response for GET/PUT /api/v1/projects/{id}/git/ssh-known-hosts.
type ProjectGitSSHKnownHosts struct {
	ProjectID        string `json:"project_id"`
	Version          int    `json:"version"`
	KnownHosts       string `json:"known_hosts,omitempty"`
	KnownHostsSource string `json:"known_hosts_source,omitempty"`
}

// PutProjectGitSSHKnownHostsRequest is the request body for PUT /api/v1/projects/{id}/git/ssh-known-hosts.
type PutProjectGitSSHKnownHostsRequest struct {
	KnownHosts      string `json:"known_hosts"`
	Source          string `json:"source,omitempty"`
	ExpectedVersion int    `json:"expected_version"`
}

// ScanProjectGitSSHKnownHostsRequest is the request body for POST /api/v1/projects/{id}/git/ssh-known-hosts/scan.
type ScanProjectGitSSHKnownHostsRequest struct {
	Host string `json:"host"`
	Port int    `json:"port,omitempty"`
}

// ScannedSSHHostKey describes one host key returned by ScanGitSSHKnownHosts.
type ScannedSSHHostKey struct {
	KeyType        string `json:"key_type"`
	Fingerprint    string `json:"fingerprint"`
	PublicKey      string `json:"public_key"`
	KnownHostsLine string `json:"known_hosts_line"`
}

// ScanProjectGitSSHKnownHostsResponse is the response for POST /api/v1/projects/{id}/git/ssh-known-hosts/scan.
type ScanProjectGitSSHKnownHostsResponse struct {
	Host       string              `json:"host"`
	Port       int                 `json:"port"`
	Keys       []ScannedSSHHostKey `json:"keys"`
	KnownHosts string              `json:"known_hosts"`
}

func (s *projectService) GetGitSSHKey(ctx context.Context, projectID string) (*ProjectGitSSHKey, error) {
	if projectID == "" {
		return nil, errors.New("project ID is required")
	}
	path := "/api/v1/projects/" + url.PathEscape(projectID) + "/git/ssh-key"
	resp, err := s.c.get(ctx, path, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectGitSSHKey](resp)
}

func (s *projectService) PutGitSSHKey(ctx context.Context, projectID string, req *PutProjectGitSSHKeyRequest) (*ProjectGitSSHKey, error) {
	if projectID == "" {
		return nil, errors.New("project ID is required")
	}
	if req == nil {
		return nil, errors.New("request is required")
	}
	path := "/api/v1/projects/" + url.PathEscape(projectID) + "/git/ssh-key"
	resp, err := s.c.put(ctx, path, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectGitSSHKey](resp)
}

func (s *projectService) DeleteGitSSHKey(ctx context.Context, projectID string) error {
	if projectID == "" {
		return errors.New("project ID is required")
	}
	path := "/api/v1/projects/" + url.PathEscape(projectID) + "/git/ssh-key"
	resp, err := s.c.delete(ctx, path, nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}

func (s *projectService) GetGitSSHKnownHosts(ctx context.Context, projectID string) (*ProjectGitSSHKnownHosts, error) {
	if projectID == "" {
		return nil, errors.New("project ID is required")
	}
	path := "/api/v1/projects/" + url.PathEscape(projectID) + "/git/ssh-known-hosts"
	resp, err := s.c.get(ctx, path, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectGitSSHKnownHosts](resp)
}

func (s *projectService) PutGitSSHKnownHosts(ctx context.Context, projectID string, req *PutProjectGitSSHKnownHostsRequest) (*ProjectGitSSHKnownHosts, error) {
	if projectID == "" {
		return nil, errors.New("project ID is required")
	}
	if req == nil {
		return nil, errors.New("request is required")
	}
	path := "/api/v1/projects/" + url.PathEscape(projectID) + "/git/ssh-known-hosts"
	resp, err := s.c.put(ctx, path, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ProjectGitSSHKnownHosts](resp)
}

func (s *projectService) ScanGitSSHKnownHosts(ctx context.Context, projectID string, req *ScanProjectGitSSHKnownHostsRequest) (*ScanProjectGitSSHKnownHostsResponse, error) {
	if projectID == "" {
		return nil, errors.New("project ID is required")
	}
	if req == nil || req.Host == "" {
		return nil, errors.New("host is required")
	}
	path := "/api/v1/projects/" + url.PathEscape(projectID) + "/git/ssh-known-hosts/scan"
	resp, err := s.c.post(ctx, path, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ScanProjectGitSSHKnownHostsResponse](resp)
}
