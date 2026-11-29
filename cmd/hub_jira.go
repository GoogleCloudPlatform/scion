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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var hubJiraCmd = &cobra.Command{
	Use:   "jira",
	Short: "Configure and inspect the Hub's Jira Cloud integration",
	Long: `Configure and inspect the Hub's Jira Cloud site integration.

Requires the hub.jira_integration experiment to be enabled on the Hub and
Hub admin permissions (hub.jira.read / hub.jira.update).`,
}

func init() {
	hubCmd.AddCommand(hubJiraCmd)
}

func hubJiraClient(cmd *cobra.Command) (hubclient.JiraService, context.Context, context.CancelFunc, error) {
	if _, err := settingsOutputFormat(); err != nil {
		return nil, nil, nil, err
	}
	_, client, err := loadHubClient()
	if err != nil {
		return nil, nil, nil, err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
	return client.Jira(), ctx, cancel, nil
}

func printJiraConfig(out, errw io.Writer, cfg *hubclient.JiraConfig) {
	_, _ = fmt.Fprintf(out, "Site URL:          %s\n", orDash(cfg.SiteURL))
	_, _ = fmt.Fprintf(out, "Cloud ID:          %s\n", orDash(cfg.CloudID))
	_, _ = fmt.Fprintf(out, "Cloud ID Resolved: %v\n", cfg.Readiness.CloudIDResolved)
	_, _ = fmt.Fprintf(out, "Webhooks Enabled:  %v\n", cfg.WebhooksEnabled)
	_, _ = fmt.Fprintf(out, "Webhook URL:       %s\n", orDash(cfg.WebhookURL))
	_, _ = fmt.Fprintf(out, "Webhook Secret:    %s\n", jiraSecretSetLabel(cfg.WebhookSecretSet))
	if cfg.PreviousSecretExpiresAt != nil {
		_, _ = fmt.Fprintf(out, "Previous Secret:   valid until %s\n", cfg.PreviousSecretExpiresAt.UTC().Format(time.RFC3339))
	}
	_, _ = fmt.Fprintf(out, "MCP Enabled:       %v\n", cfg.MCPEnabled)
	_, _ = fmt.Fprintf(out, "MCP URL:           %s\n", orDash(cfg.MCPURL))
	if cfg.CloudIDError != "" {
		_, _ = fmt.Fprintf(errw, "Warning: failed to resolve cloud_id automatically: %s\n", cfg.CloudIDError)
	}
}

func jiraSecretSetLabel(set bool) string {
	if set {
		return "set"
	}
	return "not set"
}
