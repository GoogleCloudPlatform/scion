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

package telegram

// The agent's creator talks to it in a direct message with
// the bot. Agent messages to a linked user with no remembered chat go to that
// user's DM (resolveRecipientChats); text in the DM goes to the agent the user
// replied to, named with @agent (or @project/agent), or talked to last.

import (
	"context"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
)

const dmHelpText = "Reply to an agent's message, or start with @agent (or @project/agent), to write to an agent. /help lists commands."

// dmTarget is the agent a user last talked to in their DM with the bot.
type dmTarget struct{ projectID, agentSlug string }

// rememberDMTarget records the agent a user last talked to in their DM.
// dmLastTarget is in memory only: after a restart the user replies to a
// message or names the agent.
func (b *TelegramBrokerV2) rememberDMTarget(telegramUserID, projectID, agentSlug string) {
	if telegramUserID != "" && projectID != "" && agentSlug != "" {
		b.dmLastTarget.Store(telegramUserID, dmTarget{projectID, agentSlug})
	}
}

// clearDMTargets forgets the DM target of a user, or of every user when
// telegramUserID is empty.
func (b *TelegramBrokerV2) clearDMTargets(telegramUserID string) {
	if telegramUserID != "" {
		b.dmLastTarget.Delete(telegramUserID)
		return
	}
	b.dmLastTarget.Range(func(k, _ any) bool {
		b.dmLastTarget.Delete(k)
		return true
	})
}

// rememberDMConversation records the user's DM as the chat for agent
// messages to them and as their current DM target.
func (b *TelegramBrokerV2) rememberDMConversation(ctx context.Context, store Store, telegramUserID, projectID, agentSlug string) error {
	chatID, err := strconv.ParseInt(telegramUserID, 10, 64)
	if err != nil {
		return err
	}
	b.rememberDMTarget(telegramUserID, projectID, agentSlug)
	return store.SaveConversationContext(ctx, &ConversationContext{
		TelegramUserID: telegramUserID,
		ProjectID:      projectID,
		AgentSlug:      agentSlug,
		LastChatID:     chatID,
		LastMessageAt:  time.Now(),
	})
}

// findAgentProject returns the ID of the project, among those the user can
// read, that has an agent named slug. projectRef (slug, name or ID) narrows
// the search. ambiguous is true when several projects match.
func (b *TelegramBrokerV2) findAgentProject(ctx context.Context, hubClient HubClient, principal, projectRef, slug string) (projectID string, ambiguous bool, err error) {
	if hubClient == nil {
		return "", false, errHubNotConfigured
	}
	projects, err := hubClient.ListProjectsForUser(ctx, principal)
	if err != nil {
		return "", false, err
	}
	for _, p := range projects {
		if projectRef != "" && projectRef != p.Slug && projectRef != p.Name && projectRef != p.ID {
			continue
		}
		agents, err := hubClient.ListAgents(ctx, p.ID, principal)
		if err != nil {
			if projectRef == "" && isForbiddenHubError(err) && !isStaleLinkError(err) {
				b.log.Debug("Skipping project the hub refuses to list agents for", "project_id", p.ID, "error", err)
				continue
			}
			return "", false, err
		}
		for _, a := range agents {
			if a.Slug == slug {
				if projectID != "" {
					return "", true, nil
				}
				projectID = p.ID
			}
		}
	}
	return projectID, false, nil
}

// envDMOwnAgentsOnly names the optional environment variable that controls
// whether direct messages may reach only agents created by the sender.
// Default: false (any agent the sender can read). Set it to true when agents
// act with their creator's own credentials, so that a direct message cannot
// make another user's agent act for its creator.
const envDMOwnAgentsOnly = "SCION_TELEGRAM_DM_OWN_AGENTS_ONLY"

// configKeyDMOwnAgentsOnly is the plugin config key of the same setting;
// it wins over envDMOwnAgentsOnly.
const configKeyDMOwnAgentsOnly = "dm_own_agents_only"

// agentOwnedBy reports whether the agent slug in the project was created by
// (or is owned by) the linked Hub user. Unknown ownership is not owned.
func (b *TelegramBrokerV2) agentOwnedBy(ctx context.Context, hubClient HubClient, sender *senderLink, projectID, slug string) (bool, error) {
	uid := ""
	if sender.mapping != nil {
		uid = sender.mapping.ScionUserID
	}
	if uid == "" {
		return false, nil
	}
	if hubClient == nil {
		return false, errHubNotConfigured
	}
	agents, err := hubClient.ListAgents(ctx, projectID, sender.principal)
	if err != nil {
		return false, err
	}
	for _, a := range agents {
		if a.Slug == slug {
			// The owner is the user whose secrets the agent gets; the
			// creator counts only while no owner is recorded, so a former
			// creator loses access after an ownership transfer.
			if a.OwnerID != "" {
				return a.OwnerID == uid, nil
			}
			return a.CreatedBy == uid, nil
		}
	}
	return false, nil
}

func (b *TelegramBrokerV2) handleDirectMessage(g *configGen, tgMsg *TGMessage) {
	chatID := tgMsg.Chat.ID
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	say := func(text string) {
		g.api.SendMessage(ctx, chatID, text, "") //nolint:errcheck
	}

	sender := b.lookupSender(ctx, g.store, tgMsg.From)
	switch sender.err {
	case nil:
	case errSenderLinkStale:
		say(staleLinkText)
		return
	case errSenderNotLinked:
		say(registerHint)
		return
	default:
		say("Something went wrong. Please try again.")
		return
	}
	if tgMsg.Photo != nil || tgMsg.Document != nil || tgMsg.Audio != nil || tgMsg.Video != nil {
		say("Only text is forwarded to agents from a direct message.")
		return
	}
	userID := strconv.FormatInt(tgMsg.From.ID, 10)
	text := strings.TrimSpace(tgMsg.Text)

	if strings.HasPrefix(text, "/") {
		say("Unknown command. " + dmHelpText)
		return
	}

	var projectRef, slug, projectID string
	switch {
	case strings.HasPrefix(text, "@"):
		name, rest := text[1:], ""
		if i := strings.IndexFunc(name, unicode.IsSpace); i >= 0 {
			name, rest = name[:i], name[i:]
		}
		text = strings.TrimSpace(rest)
		// Same trailing punctuation rule as @mentions in group chats.
		name = strings.TrimRightFunc(name, func(r rune) bool {
			return unicode.IsPunct(r) && r != '_' && r != '-'
		})
		if p, s, ok := strings.Cut(name, "/"); ok {
			if p == "" {
				say(dmHelpText)
				return
			}
			projectRef, slug = p, s
		} else {
			slug = name
		}
	case b.isReplyToBot(tgMsg):
		slug = extractAgentFromBotMessage(tgMessageTextOrCaption(tgMsg.ReplyToMessage))
	default:
		if t, ok := b.dmLastTarget.Load(userID); ok {
			projectID, slug = t.(dmTarget).projectID, t.(dmTarget).agentSlug
		}
	}
	if slug == "" || text == "" {
		say(dmHelpText)
		return
	}

	if projectID == "" {
		var ambiguous bool
		var err error
		projectID, ambiguous, err = b.findAgentProject(ctx, g.hubClient, sender.principal, projectRef, slug)
		switch {
		case err != nil:
			b.log.Error("Failed to resolve agent for direct message", "agent", slug, "error", err)
			say(hubErrorText(err, sender.email(), "", "Failed to look up agents. Please try again later."))
			return
		case ambiguous:
			say("Several projects have an agent named " + slug + ". Write @project/" + slug + " <text>.")
			return
		case projectID == "":
			say("No agent named " + slug + " in your projects.")
			return
		}
	}

	if g.dmOwnAgentsOnly {
		owned, err := b.agentOwnedBy(ctx, g.hubClient, sender, projectID, slug)
		switch {
		case err != nil:
			b.log.Error("Failed to verify agent ownership for direct message", "agent", slug, "error", err)
			say(hubErrorText(err, sender.email(), "", "Failed to look up agents. Please try again later."))
			return
		case !owned:
			b.log.Info("Direct message to a foreign agent refused", "agent", slug, "project_id", projectID)
			say("The agent " + slug + " was not created by you, so I do not forward direct messages to it. Write to your own agent, or use the project group.")
			return
		}
	}

	replyContext := b.formatReplyContext(tgMsg)
	msgType := messages.TypeInstruction
	if replyContext != "" {
		msgType = messages.TypeReply
	}

	hubSenderID := userID
	if sender.mapping.ScionUserID != "" {
		hubSenderID = sender.mapping.ScionUserID
	}
	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: time.Unix(tgMsg.Date, 0).UTC().Format(time.RFC3339),
		Sender:    sender.principal,
		SenderID:  hubSenderID,
		Recipient: "agent:" + slug,
		Msg:       text,
		Type:      msgType,
		Channel:   "telegram",
		Metadata: map[string]string{
			"telegram_chat_id":    strconv.FormatInt(chatID, 10),
			"telegram_message_id": strconv.FormatInt(tgMsg.MessageID, 10),
			"project_id":          projectID,
		},
	}
	if replyContext != "" {
		msg.Metadata["RE-to"] = replyContext
	}
	topic := projectkeys.AgentTopic(projectID, slug)
	b.log.Debug("Delivering direct message", "topic", topic, "sender", sender.principal, "agent", slug)
	if status, deliveryErr := b.deliverInboundWithFeedback(ctx, topic, msg); status >= 400 {
		if deliveryErr == "" {
			deliveryErr = "HTTP " + strconv.Itoa(status)
		}
		say("Message to " + slug + " was not delivered: " + deliveryErr)
		return
	}
	if err := b.rememberDMConversation(ctx, g.store, userID, projectID, slug); err != nil {
		b.log.Warn("Failed to save DM conversation context", "error", err)
	}
}
