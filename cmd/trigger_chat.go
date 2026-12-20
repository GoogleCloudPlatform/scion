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
	"text/tabwriter"

	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

const (
	chatEnableGroupWarning  = "Enabling --group captures messages from all group conversations in the project as trigger events readable by project members holding trigger.read."
	chatEnableDirectWarning = "Enabling --direct captures members' direct messages with non-sealed project agents as trigger events readable by project members holding trigger.read."
)

var (
	triggerChatEnableGroup   bool
	triggerChatEnableDirect  bool
	triggerChatDisableGroup  bool
	triggerChatDisableDirect bool
)

var triggerChatCmd = &cobra.Command{
	Use:   "chat",
	Short: "Manage chat trigger sources for the current project",
	Long:  `Manage project-level chat trigger sources (group and direct conversations) in the current project.`,
}

var triggerChatEnableCmd = &cobra.Command{
	Use:   "enable",
	Short: "Enable project-level chat trigger sources",
	Long: `Enable project-level chat trigger sources for group and/or direct conversations.

If neither --group nor --direct is specified, both kinds are enabled.

` + chatEnableGroupWarning + `
` + chatEnableDirectWarning + `

Classifier cost note: unlike group conversations, every user text message in an enabled direct conversation resolves to the peer agent and reaches any matching System One classifier (bounded by per-conversation, per-agent, and project rate limits).`,
	Args: cobra.NoArgs,
	RunE: runTriggerChatEnable,
}

var triggerChatDisableCmd = &cobra.Command{
	Use:   "disable",
	Short: "Disable project-level chat trigger sources",
	Long: `Disable project-level chat trigger sources for group and/or direct conversations.

If neither --group nor --direct is specified, both kinds are disabled. Disabling direct conversations purges direct-conversation trigger events and fires for the project; disabling group conversations leaves historical group records intact until normal retention.`,
	Args: cobra.NoArgs,
	RunE: runTriggerChatDisable,
}

var triggerChatStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show project-level chat trigger source status",
	Long:  `Show whether group and direct chat trigger sources are enabled for the current project.`,
	Args:  cobra.NoArgs,
	RunE:  runTriggerChatStatus,
}

func resolveChatKindFlags(group, direct bool) (bool, bool) {
	if !group && !direct {
		return true, true
	}
	return group, direct
}

func runTriggerChatEnable(cmd *cobra.Command, _ []string) error {
	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	targetGroup, targetDirect := resolveChatKindFlags(triggerChatEnableGroup, triggerChatEnableDirect)
	svc := hubCtx.Client.Triggers(projectID)

	cur, err := svc.GetChatSources(ctx)
	if err != nil {
		return fmt.Errorf("failed to read chat trigger sources: %w", err)
	}

	next := hubclient.PutChatTriggerSourcesRequest{
		Group:  cur.Group || targetGroup,
		Direct: cur.Direct || targetDirect,
	}
	updated, err := svc.PutChatSources(ctx, next)
	if err != nil {
		return fmt.Errorf("failed to enable chat trigger sources: %w", err)
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(updated)
	}

	out := cmd.OutOrStdout()
	if targetGroup {
		_, _ = fmt.Fprintln(out, chatEnableGroupWarning)
	}
	if targetDirect {
		_, _ = fmt.Fprintln(out, chatEnableDirectWarning)
	}
	_, _ = fmt.Fprintf(out, "Chat trigger sources updated: group=%t direct=%t\n", updated.Group, updated.Direct)
	return nil
}

func runTriggerChatDisable(cmd *cobra.Command, _ []string) error {
	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	targetGroup, targetDirect := resolveChatKindFlags(triggerChatDisableGroup, triggerChatDisableDirect)
	svc := hubCtx.Client.Triggers(projectID)

	cur, err := svc.GetChatSources(ctx)
	if err != nil {
		return fmt.Errorf("failed to read chat trigger sources: %w", err)
	}

	nextGroup := cur.Group && !targetGroup
	nextDirect := cur.Direct && !targetDirect

	var updated *hubclient.ChatTriggerSources
	if !nextGroup && !nextDirect {
		updated, err = svc.DeleteChatSources(ctx)
	} else {
		updated, err = svc.PutChatSources(ctx, hubclient.PutChatTriggerSourcesRequest{
			Group:  nextGroup,
			Direct: nextDirect,
		})
	}
	if err != nil {
		return fmt.Errorf("failed to disable chat trigger sources: %w", err)
	}

	if isTriggerJSONOutput() {
		return outputTriggerJSON(updated)
	}

	out := cmd.OutOrStdout()
	_, _ = fmt.Fprintf(out, "Chat trigger sources updated: group=%t direct=%t\n", updated.Group, updated.Direct)
	if cur.Direct && !updated.Direct {
		_, _ = fmt.Fprintln(out, "Direct-conversation trigger events and fires for this project have been purged.")
	}
	return nil
}

func runTriggerChatStatus(cmd *cobra.Command, _ []string) error {
	hubCtx, projectID, ctx, cancel, err := triggerHubContextFn()
	if err != nil {
		return err
	}
	defer cancel()

	resp, err := hubCtx.Client.Triggers(projectID).GetChatSources(ctx)
	if err != nil {
		return fmt.Errorf("failed to get chat trigger source status: %w", err)
	}
	if isTriggerJSONOutput() {
		return outputTriggerJSON(resp)
	}

	updatedBy := resp.UpdatedBy
	if updatedBy == "" {
		updatedBy = "-"
	}
	updatedAt := "-"
	if resp.UpdatedAt != nil && !resp.UpdatedAt.IsZero() {
		updatedAt = clitime.Format(*resp.UpdatedAt, clitime.Full)
	}

	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, "GROUP\tDIRECT\tUPDATED BY\tUPDATED AT"); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "%t\t%t\t%s\t%s\n", resp.Group, resp.Direct, updatedBy, updatedAt); err != nil {
		return err
	}
	return w.Flush()
}

func init() {
	triggerChatEnableCmd.Flags().BoolVar(&triggerChatEnableGroup, "group", false, "Enable group conversations as chat trigger sources")
	triggerChatEnableCmd.Flags().BoolVar(&triggerChatEnableDirect, "direct", false, "Enable direct conversations with project agents as chat trigger sources")

	triggerChatDisableCmd.Flags().BoolVar(&triggerChatDisableGroup, "group", false, "Disable group conversations as chat trigger sources")
	triggerChatDisableCmd.Flags().BoolVar(&triggerChatDisableDirect, "direct", false, "Disable direct conversations with project agents as chat trigger sources")

	triggerChatCmd.AddCommand(triggerChatEnableCmd)
	triggerChatCmd.AddCommand(triggerChatDisableCmd)
	triggerChatCmd.AddCommand(triggerChatStatusCmd)
	triggerCmd.AddCommand(triggerChatCmd)
}
