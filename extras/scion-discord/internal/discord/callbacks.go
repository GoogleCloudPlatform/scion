package discord

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
)

// CallbackHandler processes Discord message component interactions (buttons, selects).
type CallbackHandler struct {
	store     Store
	session   *discordgo.Session
	hubClient HubClient
	log       *slog.Logger

	// deliverInbound delivers a StructuredMessage to the hub on the given topic.
	// Injected by the broker so callbacks can route responses back to agents.
	deliverInbound func(topic string, msg *messages.StructuredMessage) *hubError
}

// NewCallbackHandler creates a new CallbackHandler.
// deliverInbound is a function that posts a StructuredMessage to the hub.
func NewCallbackHandler(store Store, session *discordgo.Session, hubClient HubClient, deliverInbound func(string, *messages.StructuredMessage) *hubError, log *slog.Logger) *CallbackHandler {
	if log == nil {
		log = slog.Default()
	}
	return &CallbackHandler{
		store:          store,
		session:        session,
		hubClient:      hubClient,
		deliverInbound: deliverInbound,
		log:            log,
	}
}

// Dispatch routes a component interaction based on custom_id prefix.
func (h *CallbackHandler) Dispatch(s *discordgo.Session, i *discordgo.InteractionCreate, customID string, values []string) {
	parts := strings.SplitN(customID, ":", 3)
	if len(parts) < 2 {
		h.log.Warn("Invalid callback custom_id", "custom_id", customID)
		return
	}

	switch parts[0] {
	case "setup":
		h.handleSetupCallback(s, i, parts[1:])
	case "ask":
		h.handleAskCallback(s, i, customID)
	case "notif":
		h.handleNotifCallback(s, i, customID)
	case "settings":
		h.handleSettingsCallback(s, i, customID)
	case "default":
		h.handleDefaultCallback(s, i, customID)
	case "send":
		h.handleSendCallback(s, i, customID)
	default:
		h.log.Debug("Unhandled callback prefix", "prefix", parts[0], "custom_id", customID)
	}
}

// handleSetupCallback handles setup-related button callbacks.
func (h *CallbackHandler) handleSetupCallback(s *discordgo.Session, i *discordgo.InteractionCreate, parts []string) {
	if len(parts) == 0 {
		return
	}

	switch parts[0] {
	case "proj":
		if len(parts) < 2 {
			return
		}
		h.handleSetupProject(s, i, parts[1])
	case "dflt":
		if len(parts) < 2 {
			return
		}
		h.handleSetupDefaultAgent(s, i, parts[1])
	default:
		h.log.Debug("Unknown setup sub-action", "action", parts[0])
	}
}

// handleSetupProject handles project selection during /scion setup.
func (h *CallbackHandler) handleSetupProject(s *discordgo.Session, i *discordgo.InteractionCreate, projectID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	onBehalfOf, ok := requirePrincipal(ctx, h.store, h.log, interactionUserID(i), func(msg string) {
		h.respondUpdate(s, i, msg, nil)
	})
	if !ok {
		return
	}

	// Resolve the project slug from the user's own projects. It is "" when
	// unknown; the link then falls back to the project ID.
	projectSlug := ""
	projects, projErr := h.hubClient.ListProjectsForUser(ctx, onBehalfOf)
	if projErr != nil {
		h.log.Warn("Failed to list user projects for slug", "project_id", projectID, "error", projErr)
	}
	for _, p := range projects {
		if p.ID == projectID {
			projectSlug = p.DisplayName()
			break
		}
	}

	// Fetch agents for the selected project as the invoking user.
	agents, err := h.hubClient.ListAgents(ctx, projectID, onBehalfOf)
	if err != nil {
		h.log.Error("Failed to list agents for project", "project_id", projectID, "error", err)
		h.respondUpdate(s, i, hubErrorText(err, emailFromPrincipal(onBehalfOf), projectSlug, "Failed to fetch agents. Please try `/scion setup` again."), nil)
		return
	}
	if projectSlug == "" {
		projectSlug = projectID
	}

	// Save the link immediately with no default agent.
	h.saveChannelLink(ctx, i, projectID, projectSlug, "")

	if len(agents) == 0 {
		h.respondUpdate(s, i,
			fmt.Sprintf("Channel linked to project **%s**.", projectSlug), nil)
		return
	}

	// Build agent selection buttons for choosing a default agent.
	var rows []discordgo.MessageComponent
	var buttons []discordgo.MessageComponent
	for idx, agent := range agents {
		buttons = append(buttons, discordgo.Button{
			Label:    agent.Slug,
			Style:    discordgo.SecondaryButton,
			CustomID: fmt.Sprintf("setup:dflt:%s", agent.Slug),
		})
		if len(buttons) == 5 || idx == len(agents)-1 {
			rows = append(rows, discordgo.ActionsRow{Components: buttons})
			buttons = nil
		}
		if len(rows) >= 5 {
			break
		}
	}

	h.respondUpdate(s, i,
		fmt.Sprintf("Channel linked to project **%s**.\nChoose a default agent (receives bot @-mentions):", projectSlug),
		rows,
	)
}

// handleSetupDefaultAgent handles default agent selection during /scion setup.
// The channel link was already saved by handleSetupProject; this updates
// the default agent.
func (h *CallbackHandler) handleSetupDefaultAgent(s *discordgo.Session, i *discordgo.InteractionCreate, agentSlug string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	onBehalfOf, ok := requirePrincipal(ctx, h.store, h.log, interactionUserID(i), func(msg string) {
		h.respondUpdate(s, i, msg, nil)
	})
	if !ok {
		return
	}

	link, _ := resolveChannelLink(ctx, s, h.store, i.ChannelID)
	if link == nil {
		h.respondUpdate(s, i, "Setup session expired. Please use `/scion setup` again.", nil)
		return
	}

	if !requireProjectMembership(ctx, h.hubClient, h.log, onBehalfOf, link.ProjectID, link.ProjectSlug, func(msg string) {
		respondEphemeral(s, i, msg)
	}) {
		return
	}

	link.DefaultAgent = agentSlug
	if err := h.store.UpdateChannelLink(ctx, link); err != nil {
		h.log.Error("Failed to update default agent", "error", err, "channel_id", i.ChannelID)
		h.respondUpdate(s, i, "Failed to save default agent. Please try again.", nil)
		return
	}

	h.respondUpdate(s, i,
		fmt.Sprintf("Channel linked to project **%s**.\nDefault agent: **%s**", link.ProjectSlug, agentSlug),
		nil,
	)
	h.log.Info("Default agent set during setup",
		"channel_id", i.ChannelID,
		"project_id", link.ProjectID,
		"default_agent", agentSlug,
	)
}

// saveChannelLink persists a channel-to-project link.
// If the interaction is in a thread, the link is saved against the parent channel.
func (h *CallbackHandler) saveChannelLink(ctx context.Context, i *discordgo.InteractionCreate, projectID, projectSlug, agentSlug string) {
	linkedBy := interactionUserID(i)
	guildID := i.GuildID

	channelID := i.ChannelID
	parentID, ok := threadParentID(h.session, channelID)
	if !ok {
		h.log.Error("Failed to resolve thread parent during saveChannelLink", "channel_id", channelID)
	}
	if parentID != "" {
		channelID = parentID
	}

	// Resolve guild name from the session's guild cache.
	var guildName string
	if h.session.State != nil {
		if guild, err := h.session.State.Guild(guildID); err == nil {
			guildName = guild.Name
		}
	}

	link := &ChannelLink{
		ChannelID:        channelID,
		GuildID:          guildID,
		GuildName:        guildName,
		ProjectID:        projectID,
		ProjectSlug:      projectSlug,
		DefaultAgent:     agentSlug,
		LinkedBy:         linkedBy,
		LinkedAt:         time.Now(),
		Active:           true,
		ShowStateChanges: false,
		NotifyInGroup:    true,
	}

	if err := h.store.CreateChannelLink(ctx, link); err != nil {
		h.log.Error("Failed to save channel link", "error", err, "channel_id", i.ChannelID)
	} else {
		h.log.Info("Channel link saved",
			"channel_id", i.ChannelID,
			"guild_id", guildID,
			"guild_name", guildName,
			"project_id", projectID,
		)
	}
}

// respondUpdate edits the deferred interaction response to update the message.
// This is used after the broker has already acknowledged with
// InteractionResponseDeferredMessageUpdate.
func (h *CallbackHandler) respondUpdate(s *discordgo.Session, i *discordgo.InteractionCreate, content string, components []discordgo.MessageComponent) {
	edit := &discordgo.WebhookEdit{
		Content: &content,
	}
	if components != nil {
		edit.Components = &components
	} else {
		empty := []discordgo.MessageComponent{}
		edit.Components = &empty
	}
	_, err := s.InteractionResponseEdit(i.Interaction, edit)
	if err != nil {
		h.log.Error("Failed to edit interaction response", "error", err)
	}
}

// --- Ask-user callback handlers ---

// handleAskCallback routes ask-user component interactions.
// custom_id formats:
//   - ask:opt:<requestID>:<index>  — user picked a choice button
//   - ask:reply:<requestID>        — user clicked "Reply" (opens modal; NOT pre-acknowledged)
//   - ask:dismiss:<requestID>      — user clicked "Dismiss"
func (h *CallbackHandler) handleAskCallback(s *discordgo.Session, i *discordgo.InteractionCreate, customID string) {
	// Parse: "ask:<action>:<requestID>[:<extra>]"
	parts := strings.SplitN(customID, ":", 4)
	if len(parts) < 3 {
		h.log.Warn("Malformed ask callback custom_id", "custom_id", customID)
		return
	}
	action := parts[1]
	requestID := parts[2]

	switch action {
	case "opt":
		// ask:opt:<requestID>:<index>
		if len(parts) < 4 {
			h.log.Warn("Missing index in ask:opt callback", "custom_id", customID)
			return
		}
		idx, err := strconv.Atoi(parts[3])
		if err != nil {
			h.log.Warn("Invalid index in ask:opt callback", "custom_id", customID, "error", err)
			return
		}
		h.handleAskOption(s, i, requestID, idx)

	case "reply":
		// ask:reply:<requestID> — open a modal for free-text response.
		// NOTE: The broker must NOT pre-acknowledge this interaction with
		// InteractionResponseDeferredMessageUpdate, because we need to
		// respond with InteractionResponseModal instead.
		h.handleAskReply(s, i, requestID)

	case "dismiss":
		// ask:dismiss:<requestID>
		h.handleAskDismiss(s, i, requestID)

	default:
		h.log.Debug("Unknown ask sub-action", "action", action, "custom_id", customID)
	}
}

// checkAskUserBinding verifies that an ask-user interaction comes from the
// originating channel and, for DM-targeted prompts, from the intended
// Discord recipient.
func checkAskUserBinding(i *discordgo.InteractionCreate, pending *PendingAskUser) (string, bool) {
	if pending.ChannelID != "" && i.ChannelID != pending.ChannelID {
		return "This prompt belongs to another channel.", false
	}
	if pending.RecipientDiscordID != "" && interactionUserID(i) != pending.RecipientDiscordID {
		return "This prompt is addressed to another user.", false
	}
	return "", true
}

// isAskUserDMInteraction reports whether an ask-user interaction belongs to a
// Discord DM rather than a guild channel.
func isAskUserDMInteraction(i *discordgo.InteractionCreate, pending *PendingAskUser) bool {
	return pending.IsDM || (i.GuildID == "" && i.Member == nil && i.User != nil)
}

// handleAskOption handles a choice button click for an ask-user request.
func (h *CallbackHandler) handleAskOption(s *discordgo.Session, i *discordgo.InteractionCreate, requestID string, index int) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	onBehalfOf, ok := requirePrincipal(ctx, h.store, h.log, interactionUserID(i), func(msg string) {
		respondEphemeral(s, i, msg)
	})
	if !ok {
		return
	}

	pending, err := h.store.GetPendingAskUser(ctx, requestID)
	if err != nil {
		h.log.Error("Failed to get pending ask-user", "request_id", requestID, "error", err)
		respondEphemeral(s, i, "Error looking up request. Please try again.")
		return
	}
	if pending == nil {
		h.respondUpdate(s, i, "This request has expired or was not found.", nil)
		return
	}
	if reason, ok := checkAskUserBinding(i, pending); !ok {
		respondEphemeral(s, i, reason)
		return
	}
	if pending.Responded {
		h.respondUpdate(s, i, "This request has already been answered.", nil)
		return
	}
	if time.Now().After(pending.ExpiresAt) {
		h.respondUpdate(s, i, "This request has expired.", nil)
		return
	}
	if index < 0 || index >= len(pending.Choices) {
		h.log.Warn("Choice index out of range", "request_id", requestID, "index", index, "choices", len(pending.Choices))
		h.respondUpdate(s, i, "Invalid choice.", nil)
		return
	}

	projectSlug := projectSlugForChannel(ctx, s, h.store, pending.ChannelID, pending.ProjectID)
	if !requireProjectMembership(ctx, h.hubClient, h.log, onBehalfOf, pending.ProjectID, projectSlug, func(msg string) {
		respondEphemeral(s, i, msg)
	}) {
		return
	}

	choice := pending.Choices[index]

	// Deliver the response to the hub.
	if he := h.deliverAskUserResponse(ctx, i, pending, onBehalfOf, choice); he != nil {
		respondEphemeral(s, i, deliveryErrorText(ctx, s, h.store, h.log, he, interactionUserID(i), pending.ChannelID, pending.ProjectID))
		return
	}

	// Mark as responded.
	if err := h.store.MarkAskUserResponded(ctx, requestID); err != nil {
		h.log.Error("Failed to mark ask-user as responded", "request_id", requestID, "error", err)
	}

	// Update the original message to show the selection and disable buttons.
	h.respondUpdate(s, i, formatAskResponded(choice), nil)

	h.log.Info("Ask-user option selected",
		"request_id", requestID,
		"choice", choice,
		"user", interactionUserID(i),
	)
}

// handleAskReply opens a modal for free-text response to an ask-user request.
func (h *CallbackHandler) handleAskReply(s *discordgo.Session, i *discordgo.InteractionCreate, requestID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Since this interaction was NOT pre-acknowledged, error replies use an
	// immediate ephemeral response.
	onBehalfOf, ok := requirePrincipal(ctx, h.store, h.log, interactionUserID(i), func(msg string) {
		respondImmediateEphemeral(s, i, msg)
	})
	if !ok {
		return
	}

	pending, err := h.store.GetPendingAskUser(ctx, requestID)
	if err != nil || pending == nil {
		respondImmediateEphemeral(s, i, "This request has expired or was not found.")
		return
	}
	if reason, ok := checkAskUserBinding(i, pending); !ok {
		respondImmediateEphemeral(s, i, reason)
		return
	}
	if pending.Responded {
		respondImmediateEphemeral(s, i, "This request has already been answered.")
		return
	}
	if time.Now().After(pending.ExpiresAt) {
		respondImmediateEphemeral(s, i, "This request has expired.")
		return
	}

	projectSlug := projectSlugForChannel(ctx, s, h.store, pending.ChannelID, pending.ProjectID)
	if !requireProjectMembership(ctx, h.hubClient, h.log, onBehalfOf, pending.ProjectID, projectSlug, func(msg string) {
		respondImmediateEphemeral(s, i, msg)
	}) {
		return
	}

	// Open the modal. The prompt is included in the modal for context.
	OpenAskUserModal(s, i, requestID, "")
}

// handleAskDismiss handles the "Dismiss" button for an ask-user request.
func (h *CallbackHandler) handleAskDismiss(s *discordgo.Session, i *discordgo.InteractionCreate, requestID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	onBehalfOf, ok := requirePrincipal(ctx, h.store, h.log, interactionUserID(i), func(msg string) {
		respondEphemeral(s, i, msg)
	})
	if !ok {
		return
	}

	pending, err := h.store.GetPendingAskUser(ctx, requestID)
	if err != nil {
		h.log.Error("Failed to get pending ask-user for dismiss", "request_id", requestID, "error", err)
		respondEphemeral(s, i, "Error looking up request. Please try again.")
		return
	}
	if pending == nil {
		h.respondUpdate(s, i, "This request has expired or was not found.", nil)
		return
	}
	if reason, ok := checkAskUserBinding(i, pending); !ok {
		respondEphemeral(s, i, reason)
		return
	}
	if pending.Responded {
		h.respondUpdate(s, i, "This request has already been answered.", nil)
		return
	}

	projectSlug := projectSlugForChannel(ctx, s, h.store, pending.ChannelID, pending.ProjectID)
	if !requireProjectMembership(ctx, h.hubClient, h.log, onBehalfOf, pending.ProjectID, projectSlug, func(msg string) {
		respondEphemeral(s, i, msg)
	}) {
		return
	}

	// Mark as responded (dismissed).
	if err := h.store.MarkAskUserResponded(ctx, requestID); err != nil {
		h.log.Error("Failed to mark ask-user as dismissed", "request_id", requestID, "error", err)
	}

	// Update the original message to show dismissal and remove buttons.
	h.respondUpdate(s, i, "Dismissed.", nil)

	h.log.Info("Ask-user dismissed",
		"request_id", requestID,
		"user", interactionUserID(i),
	)
}

// deliverAskUserResponse builds a StructuredMessage from the user's response
// and delivers it to the hub, targeting the agent that asked.
func (h *CallbackHandler) deliverAskUserResponse(ctx context.Context, i *discordgo.InteractionCreate, pending *PendingAskUser, sender, responseText string) *hubError {
	if h.deliverInbound == nil {
		h.log.Error("deliverInbound not configured, cannot deliver ask-user response")
		return &hubError{StatusCode: 500, Message: "Internal error: delivery not configured"}
	}
	if sender == "" {
		return &hubError{StatusCode: 403, Code: "forbidden", Message: "linked user required"}
	}

	discordUserID := interactionUserID(i)
	topic := projectkeys.AgentTopic(pending.ProjectID, pending.AgentSlug)
	recipient := "agent:" + pending.AgentSlug
	isDM := isAskUserDMInteraction(i, pending)

	metadata := map[string]string{
		"discord_channel_id": pending.ChannelID,
		"project_id":         pending.ProjectID,
		"ask_request_id":     pending.RequestID,
	}
	if isDM {
		metadata["discord_is_dm"] = "true"
	}

	msg := &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Channel:   "discord",
		Sender:    sender,
		SenderID:  discordUserID,
		Recipient: recipient,
		Msg:       responseText,
		Type:      messages.TypeInstruction,
		Metadata:  metadata,
	}

	if he := h.deliverInbound(topic, msg); he != nil {
		h.log.Error("Failed to deliver ask-user response",
			"request_id", pending.RequestID, "error", he)
		return he
	}
	if isDM && h.store != nil && discordUserID != "" && pending.ChannelID != "" {
		if err := h.store.SetConversationContext(ctx, &ConversationContext{
			DiscordUserID: discordUserID,
			ProjectID:     pending.ProjectID,
			AgentSlug:     pending.AgentSlug,
			LastChannelID: pending.ChannelID,
			LastMessageAt: time.Now(),
		}); err != nil {
			h.log.Warn("Failed to update conversation context after DM ask-user reply",
				"request_id", pending.RequestID, "error", err)
		}
	}
	return nil
}

// --- Settings callback handlers ---

// msgSettingsOtherChannel is the reply when a settings button is pressed in a
// channel other than the one its panel was built for.
const msgSettingsOtherChannel = "These settings buttons belong to another channel. Use `/scion settings` in this channel."

const (
	msgSettingsAdminRequired        = "You need **Manage Channels** or **Administrator** permission to change channel settings."
	msgProjectMembershipCheckFailed = "Could not verify your project membership. Please try again."
)

// requireProjectMembership verifies that onBehalfOf is a member of projectID
// via hubClient.ListProjectsForUser. On error, missing client/project, or
// non-membership, it calls reply and returns false.
func requireProjectMembership(
	ctx context.Context,
	hubClient HubClient,
	log *slog.Logger,
	onBehalfOf, projectID, projectSlug string,
	reply func(string),
) bool {
	if hubClient == nil || projectID == "" {
		if log != nil {
			log.Error("Cannot verify project membership", "project_id", projectID, "hub_client_configured", hubClient != nil)
		}
		reply(msgProjectMembershipCheckFailed)
		return false
	}
	projects, err := hubClient.ListProjectsForUser(ctx, onBehalfOf)
	if err != nil {
		if log != nil {
			log.Warn("Failed to verify project membership", "project_id", projectID, "error", err)
		}
		reply(hubErrorText(err, emailFromPrincipal(onBehalfOf), projectSlug, msgProjectMembershipCheckFailed))
		return false
	}
	for _, p := range projects {
		if p.ID == projectID {
			return true
		}
	}
	reply(notProjectMemberText(emailFromPrincipal(onBehalfOf), projectSlug))
	return false
}

// respondImmediateEphemeral sends an immediate ephemeral response for an
// interaction that was not pre-acknowledged (such as ask:reply).
func respondImmediateEphemeral(s *discordgo.Session, i *discordgo.InteractionCreate, content string) {
	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: content,
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}

// projectSlugForChannel returns the linked project's slug when channelID is
// linked to projectID, or "" otherwise.
func projectSlugForChannel(ctx context.Context, s *discordgo.Session, store Store, channelID, projectID string) string {
	if link, err := resolveChannelLink(ctx, s, store, channelID); err == nil && link != nil && link.ProjectID == projectID {
		return link.ProjectSlug
	}
	return ""
}

// handleSettingsCallback toggles channel settings for the channel the button
// was pressed in. Requires channel admin permission, a linked account, and
// project membership.
// custom_id formats:
//   - settings:observe:<channelID>      — toggle observe mode
//   - settings:statechange:<channelID>  — toggle state change notifications
//
// <channelID> is the linked channel the panel was built for; a press is
// refused when it does not match the link of the channel it was pressed in.
func (h *CallbackHandler) handleSettingsCallback(s *discordgo.Session, i *discordgo.InteractionCreate, customID string) {
	parts := strings.SplitN(customID, ":", 3)
	if len(parts) < 3 {
		h.log.Warn("Malformed settings callback custom_id", "custom_id", customID)
		return
	}
	action := parts[1]
	panelChannelID := parts[2]

	if !hasChannelAdminPermission(i) {
		respondEphemeral(s, i, msgSettingsAdminRequired)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	onBehalfOf, ok := requirePrincipal(ctx, h.store, h.log, interactionUserID(i), func(msg string) {
		respondEphemeral(s, i, msg)
	})
	if !ok {
		return
	}

	link, err := resolveChannelLink(ctx, s, h.store, i.ChannelID)
	if err != nil || link == nil {
		h.respondUpdate(s, i, "This channel is no longer linked to a project.", nil)
		return
	}
	if link.ChannelID != panelChannelID {
		h.log.Warn("Settings button pressed outside its channel",
			"channel_id", i.ChannelID, "panel_channel_id", panelChannelID)
		h.respondUpdate(s, i, msgSettingsOtherChannel, nil)
		return
	}

	if !requireProjectMembership(ctx, h.hubClient, h.log, onBehalfOf, link.ProjectID, link.ProjectSlug, func(msg string) {
		respondEphemeral(s, i, msg)
	}) {
		return
	}
	channelID := link.ChannelID

	switch action {
	case "observe":
		link.ShowAgentToAgent = !link.ShowAgentToAgent
	case "statechange":
		link.ShowStateChanges = !link.ShowStateChanges
	default:
		h.log.Debug("Unknown settings action", "action", action)
		return
	}

	if err := h.store.UpdateChannelLink(ctx, link); err != nil {
		h.log.Error("Failed to update channel settings", "error", err, "channel_id", channelID)
		h.respondUpdate(s, i, "Failed to update settings. Please try again.", nil)
		return
	}

	content, components := settingsPanel(link)
	h.respondUpdate(s, i, content, components)

	h.log.Info("Channel settings updated",
		"channel_id", channelID,
		"action", action,
		"observe_mode", link.ShowAgentToAgent,
		"state_changes", link.ShowStateChanges,
	)
}

// --- Default agent callback handlers ---

// handleDefaultCallback handles default agent selection buttons.
// custom_id formats:
//   - default:set:<agentSlug>             — set channel-level default
//   - default:set:<agentSlug>:<threadID>  — set thread-level default
//   - default:none                        — clear channel-level default
//   - default:none:<threadID>             — clear thread-level default
func (h *CallbackHandler) handleDefaultCallback(s *discordgo.Session, i *discordgo.InteractionCreate, customID string) {
	parts := strings.SplitN(customID, ":", 4)
	if len(parts) < 2 {
		h.log.Warn("Malformed default callback custom_id", "custom_id", customID)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Every arm below writes a channel or thread default.
	onBehalfOf, ok := requirePrincipal(ctx, h.store, h.log, interactionUserID(i), func(msg string) {
		h.respondUpdate(s, i, msg, nil)
	})
	if !ok {
		return
	}

	link, err := resolveChannelLink(ctx, s, h.store, i.ChannelID)
	if err != nil || link == nil {
		h.respondUpdate(s, i, "This channel is not linked to a project.", nil)
		return
	}

	if !requireProjectMembership(ctx, h.hubClient, h.log, onBehalfOf, link.ProjectID, link.ProjectSlug, func(msg string) {
		respondEphemeral(s, i, msg)
	}) {
		return
	}

	action := parts[1]
	switch action {
	case "none":
		// Check for thread ID: "default:none:<threadID>"
		threadID := ""
		if len(parts) >= 3 {
			threadID = parts[2]
		}
		if threadID != "" {
			// Thread-level: delete thread default.
			if err := h.store.DeleteThreadDefault(ctx, link.ChannelID, threadID); err != nil {
				h.log.Error("Failed to clear thread default", "error", err)
				h.respondUpdate(s, i, "Failed to clear thread default. Please try again.", nil)
				return
			}
			msg := "Thread default agent cleared."
			if link.DefaultAgent != "" {
				msg += fmt.Sprintf(" Messages will use the channel default (**%s**).", link.DefaultAgent)
			}
			h.respondUpdate(s, i, msg, nil)
			h.log.Info("Thread default cleared via button", "channel_id", link.ChannelID, "thread_id", threadID)
		} else {
			// Channel-level: existing behavior.
			link.DefaultAgent = ""
			if err := h.store.UpdateChannelLink(ctx, link); err != nil {
				h.log.Error("Failed to clear default agent", "error", err)
				h.respondUpdate(s, i, "Failed to clear default agent. Please try again.", nil)
				return
			}
			h.respondUpdate(s, i, "Default agent cleared for this channel.", nil)
			h.log.Info("Default agent cleared via button", "channel_id", i.ChannelID)
		}

	case "set":
		if len(parts) < 3 {
			h.log.Warn("Missing agent slug in default:set callback", "custom_id", customID)
			return
		}
		agentSlug := parts[2]
		threadID := ""
		if len(parts) >= 4 {
			threadID = parts[3]
		}
		if threadID != "" {
			// Thread-level: set thread default.
			if err := h.store.SetThreadDefault(ctx, link.ChannelID, threadID, agentSlug); err != nil {
				h.log.Error("Failed to set thread default", "error", err)
				h.respondUpdate(s, i, "Failed to set thread default. Please try again.", nil)
				return
			}
			h.respondUpdate(s, i, fmt.Sprintf("Default agent for this thread set to **%s**.", agentSlug), nil)
			h.log.Info("Thread default set via button", "channel_id", link.ChannelID, "thread_id", threadID, "agent", agentSlug)
		} else {
			// Channel-level: existing behavior.
			link.DefaultAgent = agentSlug
			if err := h.store.UpdateChannelLink(ctx, link); err != nil {
				h.log.Error("Failed to set default agent", "error", err)
				h.respondUpdate(s, i, "Failed to set default agent. Please try again.", nil)
				return
			}
			h.respondUpdate(s, i, fmt.Sprintf("Default agent set to **%s** for this channel.", agentSlug), nil)
			h.log.Info("Default agent set via button", "channel_id", i.ChannelID, "agent", agentSlug)
		}

	default:
		h.log.Debug("Unknown default action", "action", action, "custom_id", customID)
	}
}

// --- Send file callback handlers ---

// handleSendCallback routes send:file button clicks.
// custom_id format: send:file:<key>
func (h *CallbackHandler) handleSendCallback(s *discordgo.Session, i *discordgo.InteractionCreate, customID string) {
	parts := strings.SplitN(customID, ":", 3)
	if len(parts) < 3 || parts[1] != "file" {
		h.log.Warn("Malformed send callback custom_id", "custom_id", customID)
		return
	}
	key := parts[2]
	handleSendFileCallback(s, i, key, h.log)
}

// --- Notification callback handlers ---

// handleNotifCallback toggles notification preferences for the project of the
// channel the button was pressed in. Only linked users can toggle them.
// custom_id formats:
//   - notif:on:<agentSlug>   — enable notifications for agent
//   - notif:off:<agentSlug>  — disable notifications for agent
func (h *CallbackHandler) handleNotifCallback(s *discordgo.Session, i *discordgo.InteractionCreate, customID string) {
	parts := strings.SplitN(customID, ":", 3)
	if len(parts) < 3 {
		h.log.Warn("Malformed notif callback custom_id", "custom_id", customID)
		return
	}
	action := parts[1]
	agentSlug := parts[2]

	enabled := action == "on"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	discordUserID := interactionUserID(i)

	onBehalfOf, ok := requirePrincipal(ctx, h.store, h.log, discordUserID, func(msg string) {
		h.respondUpdate(s, i, msg, nil)
	})
	if !ok {
		return
	}

	// Look up the channel link to determine the project.
	link, err := resolveChannelLink(ctx, s, h.store, i.ChannelID)
	if err != nil || link == nil {
		h.respondUpdate(s, i, "This channel is not linked to a project.", nil)
		return
	}

	if !requireProjectMembership(ctx, h.hubClient, h.log, onBehalfOf, link.ProjectID, link.ProjectSlug, func(msg string) {
		respondEphemeral(s, i, msg)
	}) {
		return
	}

	pref := &NotificationPref{
		DiscordUserID: discordUserID,
		ProjectID:     link.ProjectID,
		AgentSlug:     agentSlug,
		Enabled:       enabled,
		UpdatedAt:     time.Now(),
	}

	if err := h.store.SetNotificationPref(ctx, pref); err != nil {
		h.log.Error("Failed to save notification pref", "error", err)
		h.respondUpdate(s, i, "Failed to update notification preference.", nil)
		return
	}

	stateText := "enabled"
	if !enabled {
		stateText = "disabled"
	}
	h.respondUpdate(s, i,
		fmt.Sprintf("Notifications for **%s**: %s", agentSlug, stateText),
		nil,
	)

	h.log.Info("Notification preference updated",
		"user", discordUserID,
		"agent", agentSlug,
		"enabled", enabled,
	)
}
