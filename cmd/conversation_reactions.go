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
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var convReactionsJSON bool

var conversationReactionsCmd = &cobra.Command{
	Use:   "reactions <ref> <msg-id>",
	Short: "Show all reactions and reacting actors on a conversation message",
	Long: `Show the full breakdown of emoji reactions on a message, including every reacting
actor and timestamp (reactedAt).

<ref> accepts conv:<uuid>, <uuid> (full 36-character UUID or unique prefix of at least 8 hex characters), @<agent>, or #<thread>.
<msg-id> is the full 36-character UUID of the target message.

Examples:
  scion conversation reactions conv:<uuid> <msg-id>
  scion conversation reactions #general <msg-id> --json`,
	Args: cobra.ExactArgs(2),
	RunE: runConversationReactions,
}

func init() {
	conversationReactionsCmd.Flags().BoolVar(&convReactionsJSON, "json", false, "Output in JSON format")
	conversationCmd.AddCommand(conversationReactionsCmd)
}

func runConversationReactions(cmd *cobra.Command, args []string) error {
	if convReactionsJSON {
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

	detail, err := client.Conversations().ListReactions(ctx, conversationID, args[1])
	if err != nil {
		return fmt.Errorf("failed to list reactions: %w", err)
	}

	if isJSONOutput() {
		return outputJSON(detail)
	}

	return writeMessageReactionsDetailText(cmd.OutOrStdout(), detail)
}

func writeMessageReactionsDetailText(w io.Writer, detail *store.MessageReactions) error {
	if detail == nil || len(detail.Items) == 0 {
		_, err := fmt.Fprintln(w, "No reactions.")
		return err
	}
	for i, item := range detail.Items {
		if i > 0 {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
		header := item.Emoji
		if item.Name != "" {
			header += fmt.Sprintf(" (%s)", item.Name)
		}
		header += fmt.Sprintf(" — %d", item.Count)
		if item.Mine {
			header += " (including you)"
		}
		if _, err := fmt.Fprintln(w, header); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, actor := range item.Actors {
			name := stripReactionActorPrefix(actor.Name)
			if name == "" {
				name = actor.ID
			}
			ts := ""
			if !actor.ReactedAt.IsZero() {
				ts = clitime.Format(actor.ReactedAt, clitime.Full)
			}
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\n", name, actor.Kind, ts)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return nil
}

func stripReactionActorPrefix(s string) string {
	s = strings.TrimPrefix(s, "user:")
	s = strings.TrimPrefix(s, "agent:")
	return s
}

func shortReactionTargetID(id string) string {
	runes := []rune(id)
	if len(runes) <= 8 {
		return id
	}
	return string(runes[:8]) + "…"
}

func reactionActorDisplayName(msg *store.Message) string {
	if msg == nil {
		return "someone"
	}
	// For user reactors, msg.Sender is "user:<email>"; prefer the display name
	// recorded at the start of the hub-generated history body ("<name> reacted …"
	// or "<name> removed …") so CLI output prints names instead of emails.
	if strings.HasPrefix(msg.Sender, "user:") && msg.Msg != "" {
		for _, sep := range []string{" reacted ", " removed "} {
			if idx := strings.Index(msg.Msg, sep); idx > 0 {
				if name := strings.TrimSpace(msg.Msg[:idx]); name != "" {
					return name
				}
			}
		}
	}
	if actor := stripReactionActorPrefix(msg.Sender); actor != "" {
		return actor
	}
	return "someone"
}

// formatReactionHistoryLine formats a TypeReaction history row for CLI display:
//
//	[reaction] alice 👍 (+1) on code-reviewer's message 1a2b3c4d… "Plan: migrate the…"
//	[reaction] alice removed 👍 (+1) on code-reviewer's message 1a2b3c4d… "Plan: migrate the…"
func formatReactionHistoryLine(msg *store.Message) string {
	if msg == nil {
		return ""
	}
	ev := msg.ReactionEvent
	if ev == nil {
		if msg.Msg != "" {
			return "[reaction] " + msg.Msg
		}
		return "[reaction]"
	}

	actor := reactionActorDisplayName(msg)

	verb := ""
	if ev.Op == "remove" {
		verb = "removed "
	}

	emojiDisp := ev.Emoji
	if ev.Name != "" {
		emojiDisp += fmt.Sprintf(" (%s)", ev.Name)
	}

	var targetPart string
	if ev.TargetMessageID != "" {
		shortID := shortReactionTargetID(ev.TargetMessageID)
		targetActor := ev.TargetSenderName
		if targetActor == "" {
			targetActor = stripReactionActorPrefix(ev.TargetSender)
		}
		if targetActor != "" {
			targetPart = fmt.Sprintf(" on %s's message %s", targetActor, shortID)
		} else {
			targetPart = fmt.Sprintf(" on message %s", shortID)
		}
	}

	var excerptPart string
	if ev.TargetExcerpt != "" {
		excerptPart = fmt.Sprintf(" %q", truncateRunes(ev.TargetExcerpt, 60, true))
	}

	return fmt.Sprintf("[reaction] %s %s%s%s%s", actor, verb, emojiDisp, targetPart, excerptPart)
}

// formatReactionSummaryLine formats a message's reaction summary for CLI display:
//
//	reactions: 👍 2 (alice, bob) · 👀 1 (code-reviewer)
func formatReactionSummaryLine(reactions *store.MessageReactions) string {
	if reactions == nil || len(reactions.Items) == 0 {
		return ""
	}
	parts := make([]string, 0, len(reactions.Items))
	for _, item := range reactions.Items {
		names := make([]string, 0, len(item.Actors)+1)
		for _, a := range item.Actors {
			name := stripReactionActorPrefix(a.Name)
			if name == "" {
				name = a.ID
			}
			if name != "" {
				names = append(names, name)
			}
		}
		if remaining := item.Count - len(item.Actors); remaining > 0 {
			names = append(names, fmt.Sprintf("+%d more", remaining))
		}
		if len(names) > 0 {
			parts = append(parts, fmt.Sprintf("%s %d (%s)", item.Emoji, item.Count, strings.Join(names, ", ")))
		} else {
			parts = append(parts, fmt.Sprintf("%s %d", item.Emoji, item.Count))
		}
	}
	return "reactions: " + strings.Join(parts, " · ")
}

func isReactionHistoryMessage(msg *store.Message) bool {
	return msg != nil && (msg.Type == messages.TypeReaction || msg.ReactionEvent != nil)
}
