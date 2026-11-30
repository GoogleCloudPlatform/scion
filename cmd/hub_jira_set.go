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
	"context"
	"fmt"
	"io"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var (
	hubJiraSetSiteURL    string
	hubJiraSetCloudID    string
	hubJiraSetMCPURL     string
	hubJiraSetWebhooks   bool
	hubJiraSetNoWebhooks bool
	hubJiraSetMCP        bool
	hubJiraSetNoMCP      bool
	hubJiraSetForce      bool
)

var hubJiraSetCmd = &cobra.Command{
	Use:   "set",
	Short: "Update the Hub's Jira Cloud site configuration",
	Long: `Update the Hub's Jira Cloud site configuration.

Only fields explicitly passed as flags are sent to the Hub. When --site-url
is set without --cloud-id, the Hub automatically resolves the Atlassian
cloud_id from {site_url}/_edge/tenant_info.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		req, opts, err := buildHubJiraSetRequest(cmd)
		if err != nil {
			return err
		}
		svc, ctx, cancel, err := hubJiraClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubJiraSet(ctx, svc, req, opts, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

func init() {
	hubJiraCmd.AddCommand(hubJiraSetCmd)
	f := hubJiraSetCmd.Flags()
	f.StringVar(&hubJiraSetSiteURL, "site-url", "", "Jira Cloud site URL (https://<tenant>.atlassian.net)")
	f.StringVar(&hubJiraSetCloudID, "cloud-id", "", "Explicit Atlassian Cloud UUID override")
	f.StringVar(&hubJiraSetMCPURL, "mcp-url", "", "Atlassian Rovo MCP server URL (https)")
	f.BoolVar(&hubJiraSetWebhooks, "webhooks", false, "Enable Jira webhook handling")
	f.BoolVar(&hubJiraSetNoWebhooks, "no-webhooks", false, "Disable Jira webhook handling")
	f.BoolVar(&hubJiraSetMCP, "mcp", false, "Enable scion-jira MCP server injection")
	f.BoolVar(&hubJiraSetNoMCP, "no-mcp", false, "Disable scion-jira MCP server injection")
	f.BoolVar(&hubJiraSetForce, "force", false, "Force site change even when project links exist")
}

func buildHubJiraSetRequest(cmd *cobra.Command) (*hubclient.UpdateJiraConfigRequest, *hubclient.UpdateJiraConfigOptions, error) {
	f := cmd.Flags()
	if f.Changed("webhooks") && f.Changed("no-webhooks") {
		return nil, nil, fmt.Errorf("cannot specify both --webhooks and --no-webhooks")
	}
	if f.Changed("mcp") && f.Changed("no-mcp") {
		return nil, nil, fmt.Errorf("cannot specify both --mcp and --no-mcp")
	}

	req := &hubclient.UpdateJiraConfigRequest{}
	anySet := false

	if f.Changed("site-url") {
		v := hubJiraSetSiteURL
		req.SiteURL = &v
		anySet = true
	}
	if f.Changed("cloud-id") {
		v := hubJiraSetCloudID
		req.CloudID = &v
		anySet = true
	}
	if f.Changed("mcp-url") {
		v := hubJiraSetMCPURL
		req.MCPURL = &v
		anySet = true
	}
	if f.Changed("webhooks") {
		v := hubJiraSetWebhooks
		req.WebhooksEnabled = &v
		anySet = true
	} else if f.Changed("no-webhooks") {
		v := !hubJiraSetNoWebhooks
		req.WebhooksEnabled = &v
		anySet = true
	}
	if f.Changed("mcp") {
		v := hubJiraSetMCP
		req.MCPEnabled = &v
		anySet = true
	} else if f.Changed("no-mcp") {
		v := !hubJiraSetNoMCP
		req.MCPEnabled = &v
		anySet = true
	}

	if !anySet {
		return nil, nil, fmt.Errorf("at least one setting flag must be specified (--site-url, --cloud-id, --mcp-url, --webhooks/--no-webhooks, or --mcp/--no-mcp)")
	}

	var opts *hubclient.UpdateJiraConfigOptions
	if hubJiraSetForce {
		opts = &hubclient.UpdateJiraConfigOptions{Force: true}
	}
	return req, opts, nil
}

func runHubJiraSet(ctx context.Context, svc hubclient.JiraService, req *hubclient.UpdateJiraConfigRequest, opts *hubclient.UpdateJiraConfigOptions, out, errw io.Writer) error {
	format, err := settingsOutputFormat()
	if err != nil {
		return err
	}
	cfg, err := svc.UpdateConfig(ctx, req, opts)
	if err != nil {
		return err
	}
	if format != "" {
		return writeStructured(out, format, cfg)
	}
	printJiraConfig(out, errw, cfg)
	return nil
}
