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
	"encoding/json"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
)

var (
	convArchiveJSON   bool
	convArchiveYes    bool
	convArchiveBulk   conversationBulkFlags
	convUnarchiveJSON bool
)

var conversationArchiveCmd = &cobra.Command{
	Use:   "archive [<conversation-ref>...]",
	Short: "Archive one or more conversations",
	Long: `Archive one or more native direct-message or project group conversations.

Archived conversations are excluded from default lists and unread counts, and
automatically unarchive when they receive a new message.

Conversation references:
  conv:<uuid>     Direct conversation ID (full 36-character UUID or unique prefix of at least 8 hex characters)
  <uuid>          Bare conversation ID (full 36-character UUID or unique prefix of at least 8 hex characters)

Bulk mode (mutually exclusive with positional references):
  Pass --inactive-days N to preview and bulk-archive inactive conversations.
  Defaults to agent DMs; use --kind, --peer-kind, --project, and --dry-run to
  narrow scope. Bulk archive prompts for confirmation unless --yes is passed.

Examples:
  scion conversation archive conv:a1b2c3d4-...
  scion conversation archive a1b2c3d4-... --json
  scion conversation archive --inactive-days 90 --dry-run
  scion conversation archive --inactive-days 90 --yes`,
	Args: cobra.ArbitraryArgs,
	RunE: runConversationArchive,
}

var conversationUnarchiveCmd = &cobra.Command{
	Use:   "unarchive <conversation-ref>...",
	Short: "Unarchive one or more conversations",
	Long: `Unarchive one or more archived native conversations so they return to default lists.

Conversation references:
  conv:<uuid>     Direct conversation ID (full 36-character UUID or unique prefix of at least 8 hex characters)
  <uuid>          Bare conversation ID (full 36-character UUID or unique prefix of at least 8 hex characters)

Examples:
  scion conversation unarchive conv:a1b2c3d4-...
  scion conversation unarchive a1b2c3d4-... --json`,
	Args: cobra.MinimumNArgs(1),
	RunE: runConversationUnarchive,
}

func init() {
	conversationCmd.AddCommand(conversationArchiveCmd)
	conversationArchiveCmd.Flags().BoolVarP(&convArchiveYes, "yes", "y", false, "Skip confirmation prompt (bulk mode)")
	conversationArchiveCmd.Flags().BoolVar(&convArchiveJSON, "json", false, "Output in JSON format")
	registerBulkFlags(conversationArchiveCmd, &convArchiveBulk, false)

	conversationCmd.AddCommand(conversationUnarchiveCmd)
	conversationUnarchiveCmd.Flags().BoolVar(&convUnarchiveJSON, "json", false, "Output in JSON format")
}

type conversationArchiveJSONResult struct {
	Archived []*hubclient.ConversationDetail `json:"archived"`
}

type conversationUnarchiveJSONResult struct {
	Unarchived []*hubclient.ConversationDetail `json:"unarchived"`
}

func runConversationArchive(cmd *cobra.Command, args []string) error {
	if convArchiveJSON {
		outputFormat = "json"
	}

	bulkMode := hasBulkModeFlag(cmd)
	if bulkMode && len(args) > 0 {
		return fmt.Errorf("cannot combine positional conversation references with bulk flags")
	}
	if !bulkMode && len(args) == 0 {
		return fmt.Errorf("requires at least 1 conversation reference, or --inactive-days for bulk mode")
	}

	if bulkMode {
		opts := convArchiveBulk
		opts.yes = convArchiveYes
		opts.project = explicitBulkProjectFlag(cmd)
		if (opts.kind == "group" || opts.kind == "all") && opts.project == "" {
			return fmt.Errorf("--kind %s requires an explicit --project/-g", opts.kind)
		}
		client, uat, err := loadHubClientForProjectResolution()
		if err != nil {
			return err
		}
		return executeConversationBulk(cmdContext(cmd), cmd, client, uat, "archive", opts)
	}

	hubCtx, client, err := requireHubClient()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(cmdContext(cmd), 30*time.Second)
	defer cancel()

	projectID := ""
	if hubCtx != nil {
		projectID = hubCtx.ProjectID
	}
	return executeConversationArchive(ctx, cmd, client, projectID, args, true)
}

func runConversationUnarchive(cmd *cobra.Command, args []string) error {
	if convUnarchiveJSON {
		outputFormat = "json"
	}

	hubCtx, client, err := requireHubClient()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(cmdContext(cmd), 30*time.Second)
	defer cancel()

	projectID := ""
	if hubCtx != nil {
		projectID = hubCtx.ProjectID
	}
	return executeConversationArchive(ctx, cmd, client, projectID, args, false)
}

func executeConversationArchive(ctx context.Context, cmd *cobra.Command, client hubclient.Client, projectID string, refs []string, archive bool) error {
	ids := make([]string, 0, len(refs))
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		id, err := resolveConversationRef(ctx, client, projectID, ref)
		if err != nil {
			return err
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}

	verb := "unarchive"
	pastTense := "Unarchived"
	if archive {
		verb = "archive"
		pastTense = "Archived"
	}

	updated := make([]*hubclient.ConversationDetail, 0, len(ids))
	var opErr error
	for _, id := range ids {
		var (
			conv *hubclient.ConversationDetail
			err  error
		)
		if archive {
			conv, err = client.Conversations().Archive(ctx, id)
		} else {
			conv, err = client.Conversations().Unarchive(ctx, id)
		}
		if err != nil {
			if apiclient.IsNotFoundError(err) {
				opErr = fmt.Errorf("conversation %s not found, or conversation lifecycle is not enabled on this hub (experiment hub.conversation_lifecycle)", id)
			} else {
				opErr = fmt.Errorf("failed to %s conversation %s: %w", verb, id, err)
			}
			break
		}
		if conv == nil {
			conv = &hubclient.ConversationDetail{}
			conv.ID = id
		}
		updated = append(updated, conv)
	}

	if len(updated) > 0 {
		if isJSONOutput() {
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			var payload any
			if archive {
				payload = conversationArchiveJSONResult{Archived: updated}
			} else {
				payload = conversationUnarchiveJSONResult{Unarchived: updated}
			}
			if err := enc.Encode(payload); err != nil {
				return err
			}
		} else {
			out := cmd.OutOrStdout()
			for _, conv := range updated {
				_, _ = fmt.Fprintf(out, "%s conversation %s\n", pastTense, conv.ID)
			}
		}
	}
	return opErr
}
