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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubJiraService struct {
	getCfg         *hubclient.JiraConfig
	updateCfg      *hubclient.JiraConfig
	rotateResp     *hubclient.JiraWebhookSecretRotateResponse
	lastReq        *hubclient.UpdateJiraConfigRequest
	lastOpts       *hubclient.UpdateJiraConfigOptions
	rotateCalls    int
	listASAResp    *hubclient.ListJiraServiceAccountsResponse
	createASAResp  *hubclient.JiraServiceAccount
	updateASAResp  *hubclient.JiraServiceAccount
	verifyASAResp  *hubclient.JiraServiceAccount
	lastCreateASA  *hubclient.CreateJiraServiceAccountRequest
	lastUpdateID   string
	lastUpdateASA  *hubclient.UpdateJiraServiceAccountRequest
	lastDeleteID   string
	lastDeleteOpts *hubclient.DeleteJiraServiceAccountOptions
	lastVerifyID   string

	deleteCfgOpts       *hubclient.DeleteJiraConfigOptions
	listLinksResp       *hubclient.ListJiraLinksResponse
	projectJiraResp     *hubclient.ProjectJiraStatus
	getProjectJiraCalls int
	assignResp          *hubclient.ProjectJiraStatus
	bindResp            *hubclient.BindProjectJiraResponse
	bindErr             error
	verifyProjResp      *hubclient.ProjectJiraStatus
	lastAssignProj      string
	lastAssignReq       *hubclient.AssignProjectJiraRequest
	lastUnassignID      string
	lastBindProj        string
	lastBindReq         *hubclient.BindProjectJiraRequest
	lastUnbindProj      string
	lastUnbindKeyID     string
	lastVerifyProj      string
}

func (s *stubJiraService) GetConfig(_ context.Context) (*hubclient.JiraConfig, error) {
	return s.getCfg, nil
}

func (s *stubJiraService) UpdateConfig(_ context.Context, req *hubclient.UpdateJiraConfigRequest, opts *hubclient.UpdateJiraConfigOptions) (*hubclient.JiraConfig, error) {
	s.lastReq = req
	s.lastOpts = opts
	return s.updateCfg, nil
}

func (s *stubJiraService) RotateWebhookSecret(_ context.Context) (*hubclient.JiraWebhookSecretRotateResponse, error) {
	s.rotateCalls++
	return s.rotateResp, nil
}

func (s *stubJiraService) ListServiceAccounts(_ context.Context) (*hubclient.ListJiraServiceAccountsResponse, error) {
	return s.listASAResp, nil
}

func (s *stubJiraService) CreateServiceAccount(_ context.Context, req *hubclient.CreateJiraServiceAccountRequest) (*hubclient.JiraServiceAccount, error) {
	s.lastCreateASA = req
	return s.createASAResp, nil
}

func (s *stubJiraService) UpdateServiceAccount(_ context.Context, id string, req *hubclient.UpdateJiraServiceAccountRequest) (*hubclient.JiraServiceAccount, error) {
	s.lastUpdateID = id
	s.lastUpdateASA = req
	return s.updateASAResp, nil
}

func (s *stubJiraService) DeleteServiceAccount(_ context.Context, id string, opts *hubclient.DeleteJiraServiceAccountOptions) error {
	s.lastDeleteID = id
	s.lastDeleteOpts = opts
	return nil
}

func (s *stubJiraService) VerifyServiceAccount(_ context.Context, id string) (*hubclient.JiraServiceAccount, error) {
	s.lastVerifyID = id
	return s.verifyASAResp, nil
}

func (s *stubJiraService) DeleteConfig(_ context.Context, opts *hubclient.DeleteJiraConfigOptions) error {
	s.deleteCfgOpts = opts
	return nil
}

func (s *stubJiraService) ListLinks(_ context.Context) (*hubclient.ListJiraLinksResponse, error) {
	return s.listLinksResp, nil
}

func (s *stubJiraService) GetProjectJira(_ context.Context, _ string) (*hubclient.ProjectJiraStatus, error) {
	s.getProjectJiraCalls++
	return s.projectJiraResp, nil
}

func (s *stubJiraService) AssignProjectJira(_ context.Context, projectID string, req *hubclient.AssignProjectJiraRequest) (*hubclient.ProjectJiraStatus, error) {
	s.lastAssignProj = projectID
	s.lastAssignReq = req
	return s.assignResp, nil
}

func (s *stubJiraService) UnassignProjectJira(_ context.Context, projectID string) error {
	s.lastUnassignID = projectID
	return nil
}

func (s *stubJiraService) BindProjectJira(_ context.Context, projectID string, req *hubclient.BindProjectJiraRequest) (*hubclient.BindProjectJiraResponse, error) {
	s.lastBindProj = projectID
	s.lastBindReq = req
	if s.bindErr != nil {
		return nil, s.bindErr
	}
	return s.bindResp, nil
}

func (s *stubJiraService) UnbindProjectJira(_ context.Context, projectID, jiraProjectID string) error {
	s.lastUnbindProj = projectID
	s.lastUnbindKeyID = jiraProjectID
	return nil
}

func (s *stubJiraService) VerifyProjectJira(_ context.Context, projectID string) (*hubclient.ProjectJiraStatus, error) {
	s.lastVerifyProj = projectID
	return s.verifyProjResp, nil
}

func TestHubJiraShow_TextAndJSON(t *testing.T) {
	prevFormat := outputFormat
	defer func() { outputFormat = prevFormat }()

	exp := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	svc := &stubJiraService{
		getCfg: &hubclient.JiraConfig{
			SiteURL:                 "https://acme.atlassian.net",
			CloudID:                 "11111111-2222-3333-4444-555555555555",
			WebhooksEnabled:         true,
			MCPEnabled:              true,
			MCPURL:                  "https://mcp.atlassian.com/v2/mcp",
			Configured:              true,
			WebhookSecretSet:        true,
			PreviousSecretExpiresAt: &exp,
			WebhookURL:              "https://hub.example.com/api/v1/webhooks/jira",
			Readiness:               hubclient.JiraReadiness{CloudIDResolved: true},
		},
	}

	// Text format
	outputFormat = ""
	var out, errw bytes.Buffer
	require.NoError(t, runHubJiraShow(context.Background(), svc, &out, &errw))
	assert.Contains(t, out.String(), "https://acme.atlassian.net")
	assert.Contains(t, out.String(), "11111111-2222-3333-4444-555555555555")
	assert.Contains(t, out.String(), "https://hub.example.com/api/v1/webhooks/jira")
	assert.Contains(t, out.String(), "2026-11-30T12:00:00Z")
	assert.Empty(t, errw.String())

	// JSON format
	outputFormat = "json"
	out.Reset()
	require.NoError(t, runHubJiraShow(context.Background(), svc, &out, &errw))
	var decoded hubclient.JiraConfig
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, "https://acme.atlassian.net", decoded.SiteURL)
	assert.True(t, decoded.WebhookSecretSet)
}

func TestHubJiraSet_OnlySendsChangedFlags(t *testing.T) {
	prevFormat := outputFormat
	defer func() { outputFormat = prevFormat }()
	outputFormat = ""

	// Build a fresh command with the same flags as hubJiraSetCmd so global flag state doesn't leak.
	cmd := &cobra.Command{Use: "set"}
	f := cmd.Flags()
	f.StringVar(&hubJiraSetSiteURL, "site-url", "", "")
	f.StringVar(&hubJiraSetCloudID, "cloud-id", "", "")
	f.StringVar(&hubJiraSetMCPURL, "mcp-url", "", "")
	f.BoolVar(&hubJiraSetWebhooks, "webhooks", false, "")
	f.BoolVar(&hubJiraSetNoWebhooks, "no-webhooks", false, "")
	f.BoolVar(&hubJiraSetMCP, "mcp", false, "")
	f.BoolVar(&hubJiraSetNoMCP, "no-mcp", false, "")
	f.BoolVar(&hubJiraSetForce, "force", false, "")

	require.NoError(t, cmd.ParseFlags([]string{"--site-url", "https://acme.atlassian.net", "--no-webhooks", "--force"}))

	req, opts, err := buildHubJiraSetRequest(cmd)
	require.NoError(t, err)
	require.NotNil(t, req.SiteURL)
	assert.Equal(t, "https://acme.atlassian.net", *req.SiteURL)
	require.NotNil(t, req.WebhooksEnabled)
	assert.False(t, *req.WebhooksEnabled)
	assert.Nil(t, req.CloudID, "unset --cloud-id must stay nil")
	assert.Nil(t, req.MCPURL, "unset --mcp-url must stay nil")
	assert.Nil(t, req.MCPEnabled, "unset --mcp/--no-mcp must stay nil")
	require.NotNil(t, opts)
	assert.True(t, opts.Force)

	svc := &stubJiraService{
		updateCfg: &hubclient.JiraConfig{
			SiteURL:      "https://acme.atlassian.net",
			CloudIDError: "tenant_info returned HTTP 502",
		},
	}
	var out, errw bytes.Buffer
	require.NoError(t, runHubJiraSet(context.Background(), svc, req, opts, &out, &errw))
	assert.Equal(t, req, svc.lastReq)
	assert.Contains(t, errw.String(), "HTTP 502")
}

func TestHubJiraRotateWebhookSecret_PrintsSecretOnceToStdoutOnly(t *testing.T) {
	prevFormat := outputFormat
	defer func() { outputFormat = prevFormat }()

	const secretVal = "super_secret_base64url_value_1234567890"
	exp := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	svc := &stubJiraService{
		rotateResp: &hubclient.JiraWebhookSecretRotateResponse{
			Secret:                  secretVal,
			PreviousSecretExpiresAt: &exp,
		},
	}

	// Text format: secret printed exactly once to stdout, nothing on stderr.
	outputFormat = ""
	var out, errw bytes.Buffer
	require.NoError(t, runHubJiraRotateWebhookSecret(context.Background(), svc, &out, &errw))
	assert.Equal(t, 1, svc.rotateCalls)
	assert.Equal(t, secretVal+"\n", out.String())
	assert.Equal(t, 1, strings.Count(out.String(), secretVal))
	assert.Empty(t, errw.String())
	assert.NotContains(t, errw.String(), secretVal)

	// JSON format: secret printed once in JSON on stdout, nothing on stderr.
	outputFormat = "json"
	out.Reset()
	errw.Reset()
	require.NoError(t, runHubJiraRotateWebhookSecret(context.Background(), svc, &out, &errw))
	var decoded hubclient.JiraWebhookSecretRotateResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, secretVal, decoded.Secret)
	assert.Empty(t, errw.String())
}

func TestHubJiraCommands_DisallowedInAgentMode(t *testing.T) {
	for _, path := range []string{
		"hub.jira",
		"hub.jira.show",
		"hub.jira.set",
		"hub.jira.rotate-webhook-secret",
		"hub.jira.links",
		"hub.jira.assign",
		"hub.jira.unassign",
	} {
		assert.False(t, agentAllowed[path], "%q must not be allowed in agent mode", path)
		assert.True(t, windowsAllowed[path], "%q must be allowed on Windows (client-only Hub API)", path)
	}
}
