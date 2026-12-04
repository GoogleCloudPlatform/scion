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
	"text/tabwriter"

	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/spf13/cobra"
)

var triggerChatCmd = &cobra.Command{
	Use:   "chat",
	Short: "Manage conversation bindings for the chat trigger source",
	Long: `Bind, list, and unbind group/topic conversations as chat trigger sources in the current project.

Binding a conversation requires being an active participant holding trigger.create in the conversation's project. Direct (1:1) conversations cannot be bound.`,
}

var triggerChatBindCmd = &cobra.Command{
	Use:   "bind <conversation-id>",
	Short: "Bind a group/topic conversation as a chat trigger source",
	Args:  cobra.ExactArgs(1),
	RunE:  runTriggerChatBind,
}

var triggerChatBindingsCmd = &cobra.Command{
	Use:     "bindings",
	Aliases: []string{"list"},
	Short:   "List conversations bound as chat trigger sources",
	Args:    cobra.NoArgs,
	RunE:    runTriggerChatBindings,
}

var triggerChatUnbindCmd = &cobra.Command{
	Use:   "unbind <conversation-id-or-binding-id>",
	Short: "Unbind a conversation from the chat trigger source",
	Args:  cobra.ExactArgs(1),
	RunE:  runTriggerChatUnbind,
}

func runTriggerChatBind(cmd *cobra.Command, args []string) error {
	hubCtx, projectID, ctx, cancel, err := triggerHubContext()
	if err != nil {
		return err
	}
	defer cancel()

	convID := strings.TrimPrefix(strings.TrimSpace(args[0]), "conv:")
	if convID == "" {
		return newUsageError("conversation ID is required")
	}
	binding, err := hubCtx.Client.Triggers(projectID).CreateChatBinding(ctx, convID)
	if err != nil {
		return fmt.Errorf("failed to bind conversation: %w", err)
	}
	if isTriggerJSONOutput() {
		return outputTriggerJSON(binding)
	}
	fmt.Printf("Bound conversation %s (binding %s)\n", binding.ConversationID, binding.ID)
	return nil
}

func runTriggerChatBindings(cmd *cobra.Command, args []string) error {
	hubCtx, projectID, ctx, cancel, err := triggerHubContext()
	if err != nil {
		return err
	}
	defer cancel()

	resp, err := hubCtx.Client.Triggers(projectID).ListChatBindings(ctx)
	if err != nil {
		return fmt.Errorf("failed to list chat trigger bindings: %w", err)
	}
	if isTriggerJSONOutput() {
		return outputTriggerJSON(resp)
	}
	if len(resp.Bindings) == 0 {
		fmt.Println("No chat trigger bindings found.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, "CONVERSATION ID\tBINDING ID\tBOUND BY\tCREATED"); err != nil {
		return err
	}
	for _, b := range resp.Bindings {
		if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			b.ConversationID,
			b.ID,
			b.BoundBy,
			clitime.Format(b.CreatedAt, clitime.Full),
		); err != nil {
			return err
		}
	}
	return w.Flush()
}

func runTriggerChatUnbind(cmd *cobra.Command, args []string) error {
	hubCtx, projectID, ctx, cancel, err := triggerHubContext()
	if err != nil {
		return err
	}
	defer cancel()

	target := strings.TrimPrefix(strings.TrimSpace(args[0]), "conv:")
	if target == "" {
		return newUsageError("conversation ID or binding ID is required")
	}
	if err := hubCtx.Client.Triggers(projectID).DeleteChatBinding(ctx, target); err != nil {
		return fmt.Errorf("failed to unbind conversation: %w", err)
	}
	if isTriggerJSONOutput() {
		return outputTriggerJSON(map[string]any{"unbound": target})
	}
	fmt.Printf("Unbound conversation %s\n", target)
	return nil
}

func init() {
	triggerChatCmd.AddCommand(triggerChatBindCmd)
	triggerChatCmd.AddCommand(triggerChatBindingsCmd)
	triggerChatCmd.AddCommand(triggerChatUnbindCmd)
	triggerCmd.AddCommand(triggerChatCmd)
}
