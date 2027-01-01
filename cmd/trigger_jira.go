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
	"fmt"
	"os"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var (
	triggerJiraSettingsEnable  bool
	triggerJiraSettingsDisable bool
)

var triggerJiraCmd = &cobra.Command{
	Use:   "jira",
	Short: "Inspect and configure Jira trigger integration",
	Long:  `Inspect Jira trigger readiness, project link summary, and readiness warnings, and enable or disable Jira trigger fan-out for the current project.`,
}

var triggerJiraStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show Jira trigger readiness, link summary, and warnings",
	Long:  `Display this project's Jira trigger settings, linked Atlassian service account and bindings summary, and any stale-preset readiness warnings.`,
	Args:  cobra.NoArgs,
	RunE:  runTriggerJiraStatus,
}

var triggerJiraSettingsCmd = &cobra.Command{
	Use:   "settings",
	Short: "View or update project Jira trigger source settings",
	Long: `View or update Jira trigger source settings for the current project.

With no flags, displays the current settings. Pass --enable or --disable to
toggle Jira trigger fan-out for this project.`,
	Args: cobra.NoArgs,
	RunE: runTriggerJiraSettings,
}

type triggerJiraStatusOutput struct {
	ProjectID       string                       `json:"project_id"`
	TriggersEnabled bool                         `json:"triggers_enabled"`
	Linked          bool                         `json:"linked"`
	Warnings        []string                     `json:"warnings,omitempty"`
	Jira            *hubclient.ProjectJiraStatus `json:"jira,omitempty"`
}

func runTriggerJiraStatus(cmd *cobra.Command, args []string) error {
	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	settings, err := hubCtx.Client.Projects().GetJiraTriggerSettings(ctx, projectID)
	if err != nil {
		return wrapHubError(err)
	}

	out := triggerJiraStatusOutput{
		ProjectID:       projectID,
		TriggersEnabled: settings.TriggersEnabled,
		Linked:          settings.Linked,
		Warnings:        settings.Warnings,
	}

	// Best-effort enrichment from GET /api/v1/projects/{id}/jira for site, ASA,
	// and bindings summary. Auth/not-found errors are ignored silently; transient
	// errors warn on stderr while still rendering trigger settings.
	if jiraStatus, jErr := hubCtx.Client.Jira().GetProjectJira(ctx, projectID); jErr == nil && jiraStatus != nil {
		out.Jira = jiraStatus
	} else if jErr != nil && !apiclient.IsForbiddenError(jErr) && !apiclient.IsUnauthorizedError(jErr) && !apiclient.IsNotFoundError(jErr) {
		fmt.Fprintf(os.Stderr, "Warning: could not fetch project Jira link summary: %s\n", triggerTerminalText(jErr.Error(), false))
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(out)
	}

	printTriggerJiraStatus(&out)
	return nil
}

func printTriggerJiraStatus(out *triggerJiraStatusOutput) {
	fmt.Println("Jira Trigger Status:")
	fmt.Printf("  Project:          %s\n", triggerTerminalText(out.ProjectID, false))
	fmt.Printf("  Linked:           %t\n", out.Linked)
	fmt.Printf("  Triggers Enabled: %t\n", out.TriggersEnabled)

	if out.Jira != nil {
		fmt.Printf("  Readiness:        %s\n", triggerJiraReadinessLabel(out))
		if out.Jira.SiteURL != "" {
			fmt.Printf("  Site URL:         %s\n", triggerTerminalText(out.Jira.SiteURL, false))
		}
		if out.Jira.ServiceAccount != nil {
			asaLabel := triggerTerminalText(out.Jira.ServiceAccount.Name, false)
			if out.Jira.ServiceAccount.Status.State != "" {
				asaLabel += fmt.Sprintf(" (%s)", triggerTerminalText(out.Jira.ServiceAccount.Status.State, false))
			}
			fmt.Printf("  Service Account:  %s\n", asaLabel)
		}
		if out.Jira.AccessLevel != "" {
			fmt.Printf("  Access Level:     %s\n", triggerTerminalText(out.Jira.AccessLevel, false))
		}
		if len(out.Jira.Bindings) > 0 {
			keys := make([]string, len(out.Jira.Bindings))
			for i, b := range out.Jira.Bindings {
				key := triggerTerminalText(b.JiraProjectKey, false)
				if b.State != "" && b.State != "ok" {
					key += fmt.Sprintf(" [%s]", triggerTerminalText(b.State, false))
				}
				keys[i] = key
			}
			fmt.Printf("  Bindings:         %s\n", strings.Join(keys, ", "))
		} else {
			fmt.Printf("  Bindings:         (none)\n")
		}
	}

	if len(out.Warnings) > 0 {
		fmt.Println()
		fmt.Println("Warnings:")
		for _, w := range out.Warnings {
			fmt.Printf("  - %s\n", triggerTerminalText(w, false))
		}
	}
}

func triggerJiraReadinessLabel(out *triggerJiraStatusOutput) string {
	if out == nil || out.Jira == nil {
		return "not ready"
	}
	if !out.Linked || !out.Jira.Linked {
		return "not ready (not linked)"
	}
	if !out.TriggersEnabled {
		return "not ready (triggers disabled)"
	}
	if !out.Jira.EffectiveReady {
		return "not ready"
	}
	total := len(out.Jira.Bindings)
	if total == 0 {
		return "not ready (no Jira project bindings)"
	}
	okCount := 0
	for _, b := range out.Jira.Bindings {
		if b.State == "" || b.State == "ok" {
			okCount++
		}
	}
	if okCount == 0 {
		return "not ready (no healthy Jira project bindings)"
	}
	if okCount < total {
		return fmt.Sprintf("partial (%d/%d bindings ok)", okCount, total)
	}
	return "ready"
}

func runTriggerJiraSettings(cmd *cobra.Command, args []string) error {
	enableSet := triggerJiraSettingsEnable
	disableSet := triggerJiraSettingsDisable
	if enableSet && disableSet {
		return newUsageError("--enable and --disable cannot be used together")
	}

	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	var result *hubclient.ProjectJiraTriggerSettings
	updating := enableSet || disableSet
	if !updating {
		result, err = hubCtx.Client.Projects().GetJiraTriggerSettings(ctx, projectID)
		if err != nil {
			return wrapHubError(err)
		}
	} else {
		desired := enableSet
		result, err = hubCtx.Client.Projects().UpdateJiraTriggerSettings(ctx, projectID, &hubclient.UpdateProjectJiraTriggerSettingsRequest{
			TriggersEnabled: &desired,
		})
		if err != nil {
			return wrapHubError(err)
		}
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(result)
	}

	if updating {
		fmt.Println("Updated Jira trigger source settings:")
	} else {
		fmt.Println("Jira trigger source settings:")
	}
	fmt.Printf("  Linked:           %t\n", result.Linked)
	fmt.Printf("  Triggers Enabled: %t\n", result.TriggersEnabled)
	if len(result.Warnings) > 0 {
		fmt.Println("  Warnings:")
		for _, w := range result.Warnings {
			fmt.Printf("    - %s\n", triggerTerminalText(w, false))
		}
	}
	return nil
}

func init() {
	triggerJiraCmd.AddCommand(triggerJiraStatusCmd)
	triggerJiraCmd.AddCommand(triggerJiraSettingsCmd)

	triggerJiraSettingsCmd.Flags().BoolVar(&triggerJiraSettingsEnable, "enable", false, "Enable Jira trigger fan-out for this project")
	triggerJiraSettingsCmd.Flags().BoolVar(&triggerJiraSettingsDisable, "disable", false, "Disable Jira trigger fan-out for this project")
}
