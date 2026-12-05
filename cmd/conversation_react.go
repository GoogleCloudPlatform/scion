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
	"time"

	"github.com/spf13/cobra"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/webchat"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
)

var (
	convReactRemove bool
	convReactJSON   bool
)

var conversationReactCmd = &cobra.Command{
	Use:   "react <ref> <msg-id> <emoji>",
	Short: "Add or remove an emoji reaction on a conversation message",
	Long: `Add or remove a curated emoji reaction on a live message in a native conversation.

<ref> accepts conv:<uuid>, <uuid> (full 36-character UUID or unique prefix of at least 8 hex characters), @<agent>, or #<thread>.
<msg-id> is the full 36-character UUID of the target message.
<emoji> accepts either a canonical emoji glyph (for example 👍) or its bare shortcode
(for example +1, eyes, white_check_mark, stop_sign).

Adding an existing reaction or removing an absent one is idempotent.

Examples:
  scion conversation react conv:<uuid> <msg-id> +1
  scion conversation react #general <msg-id> 👍
  scion conversation react @code-reviewer <msg-id> eyes --remove`,
	Args: cobra.ExactArgs(3),
	RunE: runConversationReact,
}

func init() {
	conversationReactCmd.Flags().BoolVar(&convReactRemove, "remove", false, "Remove your reaction instead of adding it")
	conversationReactCmd.Flags().BoolVar(&convReactJSON, "json", false, "Output in JSON format")
	conversationCmd.AddCommand(conversationReactCmd)
}

func runConversationReact(cmd *cobra.Command, args []string) error {
	if convReactJSON {
		outputFormat = "json"
	}

	settings, client, err := requireHubClient()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(cmdContext(cmd), 30*time.Second)
	defer cancel()

	conversationID, err := resolveConversationRef(ctx, client, optionalProjectID(settings), args[0])
	if err != nil {
		return err
	}

	messageID := args[1]
	emoji := args[2]
	display := reactionDisplayEmoji(emoji)

	var resp *hubclient.ReactionChangeResponse
	if convReactRemove {
		resp, err = client.Conversations().RemoveReaction(ctx, conversationID, messageID, emoji)
	} else {
		resp, err = client.Conversations().AddReaction(ctx, conversationID, messageID, emoji)
	}
	if err != nil {
		if convReactRemove {
			return fmt.Errorf("failed to remove reaction: %w", err)
		}
		return fmt.Errorf("failed to add reaction: %w", err)
	}

	if isJSONOutput() {
		return outputJSON(resp)
	}

	out := cmd.OutOrStdout()
	if convReactRemove {
		if resp.Changed {
			_, _ = fmt.Fprintf(out, "Removed %s from message %s\n", display, messageID)
		} else {
			_, _ = fmt.Fprintf(out, "No %s reaction to remove on message %s\n", display, messageID)
		}
	} else {
		if resp.Changed {
			_, _ = fmt.Fprintf(out, "Reacted %s to message %s\n", display, messageID)
		} else {
			_, _ = fmt.Fprintf(out, "Already reacted %s to message %s\n", display, messageID)
		}
	}
	if summary := formatReactionSummaryLine(&resp.Reactions); summary != "" {
		_, _ = fmt.Fprintln(out, summary)
	}
	return nil
}

// reactionDisplayEmoji returns the canonical glyph for a typed emoji token
// (glyph or shortcode), so output is the same whichever form was typed. The
// hub rejects an unknown token, so the typed form only survives on that path.
func reactionDisplayEmoji(token string) string {
	if glyph, _, ok := webchat.NormalizeReactionEmoji(token); ok {
		return glyph
	}
	return token
}
