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
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
)

// conversationLinkResult is the JSON representation printed by
// `scion conversation link --json`.
type conversationLinkResult struct {
	URL             string `json:"url"`
	HubPublicURL    string `json:"hubPublicUrl"`
	ProjectID       string `json:"projectId,omitempty"`
	ConversationID  string `json:"conversationId"`
	ConversationKey string `json:"conversationKey"`
	MessageID       string `json:"messageId,omitempty"`
}

// conversationLinkCmd prints a web permalink for a conversation or message.
var conversationLinkCmd = &cobra.Command{
	Use:   "link <conversation-ref> [<message-id>]",
	Short: "Print a web permalink for a conversation or message",
	Long: `Print the Hub web URL for a native conversation, or for a specific message in it.

Resolves the conversation through the Hub as the calling principal (enforcing
the same access checks as other conversation commands) and builds the canonical
web chat route on the Hub's public URL, with an optional #msg-<id> anchor.

When <message-id> is provided, the command verifies via the Hub that the
message belongs to the conversation before printing the link.

Conversation references:
  conv:<uuid>     Direct conversation ID (full 36-character UUID or unique prefix of at least 8 hex characters)
  <uuid>          Bare conversation ID (full 36-character UUID or unique prefix of at least 8 hex characters)
  @<agent-name>   Agent DM conversation
  #<thread-name>  Named thread conversation

Examples:
  scion conversation link conv:a1b2c3d4-...
  scion conversation link conv:a1b2c3d4-... msg-uuid-here
  scion conversation link @my-agent --json
  scion conversation link #design-thread msg-uuid-here --json`,
	Args: cobra.RangeArgs(1, 2),
	RunE: runConversationLink,
}

func init() {
	conversationCmd.AddCommand(conversationLinkCmd)
}

func runConversationLink(cmd *cobra.Command, args []string) error {
	settings, client, err := requireHubClient()
	if err != nil {
		return err
	}

	hubPublicURL := strings.TrimRight(strings.TrimSpace(invocationHubEndpoint()), "/")
	if hubPublicURL == "" {
		return errHubNotConfigured
	}

	ctx, cancel := context.WithTimeout(cmdContext(cmd), 30*time.Second)
	defer cancel()

	var messageID string
	if len(args) == 2 {
		messageID = strings.TrimSpace(args[1])
		if messageID == "" {
			return newUsageError("message ID must not be empty")
		}
	}

	return executeConversationLink(
		ctx,
		client,
		optionalProjectID(settings),
		hubPublicURL,
		args[0],
		messageID,
		isJSONOutput(),
		cmd.OutOrStdout(),
	)
}

// executeConversationLink resolves refStr (and optional messageID) against
// client and writes the resulting web permalink (or JSON breakdown) to out.
func executeConversationLink(
	ctx context.Context,
	client hubclient.Client,
	projectID string,
	hubPublicURL string,
	refStr string,
	messageID string,
	jsonOut bool,
	out io.Writer,
) error {
	conversationID, err := resolveConversationRef(ctx, client, projectID, refStr)
	if err != nil {
		return err
	}

	conv, err := client.Conversations().Get(ctx, conversationID)
	if err != nil {
		return formatConversationAccessError(conversationID, "get conversation", err)
	}

	convProjectID, convKey, err := extractConversationLinkTarget(conv)
	if err != nil {
		return err
	}

	if messageID != "" {
		msg, msgErr := client.Conversations().GetMessage(ctx, conversationID, messageID)
		if msgErr != nil {
			var apiErr *apiclient.APIError
			if errors.As(msgErr, &apiErr) && apiErr.IsNotFound() && looksLikeTruncatedUUID(messageID) {
				return fmt.Errorf("failed to get message: message %q not found (a full 36-character message ID is required; use 'scion conversation messages %s --full' to list full message IDs): %w", messageID, conversationID, msgErr)
			}
			return formatConversationAccessError(conversationID, "get message", msgErr)
		}
		if msg != nil && msg.ID != "" {
			messageID = msg.ID
		}
	}

	base := strings.TrimRight(strings.TrimSpace(hubPublicURL), "/")
	permalink, err := buildConversationPermalink(base, convProjectID, convKey, messageID)
	if err != nil {
		return err
	}

	result := conversationLinkResult{
		URL:             permalink,
		HubPublicURL:    base,
		ProjectID:       convProjectID,
		ConversationID:  conv.ID,
		ConversationKey: convKey,
		MessageID:       messageID,
	}

	if jsonOut {
		return writeJSONTo(out, result)
	}
	_, err = fmt.Fprintln(out, result.URL)
	return err
}

// extractConversationLinkTarget extracts the web chat route target (projectID,
// conversationKey) from a Hub conversation response, mirroring
// conversationChatPath in web/src/client/chat-routes.ts.
func extractConversationLinkTarget(conv *hubclient.ConversationDetail) (projectID, conversationKey string, err error) {
	if conv == nil {
		return "", "", fmt.Errorf("conversation response is empty")
	}
	if conv.Surface != "native" {
		return "", "", fmt.Errorf("conversation %s has no web chat URL (surface %q is not native)", conv.ID, conv.Surface)
	}

	switch conv.Kind {
	case "direct":
		key := strings.TrimSpace(conv.ExternalRef)
		if !strings.HasPrefix(key, "dm:") {
			return "", "", fmt.Errorf("conversation %s has no web chat URL (direct conversation is missing a dm: key)", conv.ID)
		}
		return "", key, nil

	case "group":
		projID, topicID, parseErr := messaging.ParseThreadConversationExternalRef(conv.ExternalRef)
		if parseErr != nil {
			return "", "", fmt.Errorf("conversation %s has no web chat URL (group conversation is not linked to a native web chat thread)", conv.ID)
		}
		return projID, topicID, nil

	default:
		return "", "", fmt.Errorf("conversation %s has no web chat URL (unsupported kind %q)", conv.ID, conv.Kind)
	}
}

// chatConversationPath mirrors chatConversationPath in
// web/src/client/chat-routes.ts, including exact encodeURIComponent escaping:
//   - DM keys ("dm:..."): /chat/dm/<encodeURIComponent(key)>
//   - Space threads:      /chat/space/<encodeURIComponent(projectID)>/thread/<encodeURIComponent(key)>
func chatConversationPath(projectID, conversationKey string) (string, error) {
	key := strings.TrimSpace(conversationKey)
	if key == "" {
		return "", fmt.Errorf("conversation key must not be empty")
	}
	if strings.HasPrefix(key, "dm:") {
		return "/chat/dm/" + encodeURIComponent(key), nil
	}
	proj := strings.TrimSpace(projectID)
	if proj == "" {
		return "", fmt.Errorf("project ID is required for non-DM conversation %q", key)
	}
	return "/chat/space/" + encodeURIComponent(proj) + "/thread/" + encodeURIComponent(key), nil
}

// buildConversationPermalink builds the full web permalink for a conversation
// and optional message ID, mirroring chatConversationPath in
// web/src/client/chat-routes.ts and the #msg-<encodeURIComponent(id)> anchor
// in web/src/components/shared/chat/chat-thread.ts.
func buildConversationPermalink(hubPublicURL, projectID, conversationKey, messageID string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(hubPublicURL), "/")
	if base == "" {
		return "", fmt.Errorf("hub public URL must not be empty")
	}
	path, err := chatConversationPath(projectID, conversationKey)
	if err != nil {
		return "", err
	}
	u := base + path
	if msgID := strings.TrimSpace(messageID); msgID != "" {
		u += "#msg-" + encodeURIComponent(msgID)
	}
	return u, nil
}

// encodeURIComponent mirrors JavaScript's encodeURIComponent (ECMA-262 §19.2.6.5):
// leaves A-Z, a-z, 0-9, '-', '_', '.', '!', '~', '*', '\”, '(', ')' unescaped
// and percent-encodes every other UTF-8 byte with uppercase hex digits.
//
// Go's url.PathEscape does not escape ':' (or '@', '&', '=', '+', '$', ',', ';'),
// whereas web/src/client/chat-routes.ts relies on encodeURIComponent escaping
// colons in DM keys (e.g. "dm:agent:..." -> "dm%3Aagent%3A...").
func encodeURIComponent(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isURIComponentUnescaped(c) {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0F])
	}
	return b.String()
}

func isURIComponentUnescaped(c byte) bool {
	if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '-', '_', '.', '!', '~', '*', '\'', '(', ')':
		return true
	}
	return false
}
