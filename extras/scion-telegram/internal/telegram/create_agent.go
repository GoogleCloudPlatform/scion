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

// /new creates an agent in the group's linked project, or in a project named
// in a direct message, as the linked Scion user (X-Scion-On-Behalf-Of). The
// hub enforces project RBAC (agent:create) for that user.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// createAgentTimeout bounds a create: the hub dispatches container
// create+start synchronously, which routinely takes 30-120s.
const createAgentTimeout = 5 * time.Minute

// errAgentExists is returned when the hub answers a create with 200: the
// agent name is taken (an existing agent was resumed or a create is in flight).
var errAgentExists = errors.New("an agent with this name already exists (resumed or still being created) - use a different name")

const newUsage = "Usage: /new <name> [template=<template>] <task> (in a group linked to a project)\n" +
	"or /new <project> <name> [template=<template>] <task> (in a direct message).\n" +
	"The agent is created as your Scion account and talks to you in a direct message."

// CreateAgentRequest is the body of POST /api/v1/projects/{id}/agents.
type CreateAgentRequest struct {
	Name     string `json:"name"`
	Template string `json:"template,omitempty"`
	Task     string `json:"task,omitempty"`
	// RuntimeBrokerID selects the runtime broker that runs the agent. Empty
	// uses the project's default broker.
	RuntimeBrokerID string `json:"runtimeBrokerId,omitempty"`
	// Notify subscribes the creator to the agent's state changes.
	Notify bool `json:"notify,omitempty"`
	// AgentRole is the Hub role of the agent (none, readonly, baseline, full);
	// empty keeps the Hub's default.
	AgentRole string `json:"agentRole,omitempty"`
}

// CreatedAgent is the part of the hub's create response the bot reports.
type CreatedAgent struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// AgentCreator is implemented by hub clients that can create agents.
type AgentCreator interface {
	CreateAgent(ctx context.Context, projectID string, req CreateAgentRequest, onBehalfOf string) (*CreatedAgent, error)
}

func (c *httpHubClient) CreateAgent(ctx context.Context, projectID string, req CreateAgentRequest, onBehalfOf string) (*CreatedAgent, error) {
	endpoint := fmt.Sprintf("%s/api/v1/projects/%s/agents", c.hubURL, neturl.PathEscape(projectID))
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal create agent request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create agent request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	setOnBehalfOf(httpReq, onBehalfOf)
	if err := c.signRequest(httpReq); err != nil {
		return nil, fmt.Errorf("sign request: %w", err)
	}

	// The shared client has a short timeout; creates need the long one.
	client := &http.Client{Timeout: createAgentTimeout, Transport: c.httpClient.Transport}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("create agent request failed: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusCreated:
		var result struct {
			Agent CreatedAgent `json:"agent"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return nil, fmt.Errorf("decode create agent response: %w", err)
		}
		return &result.Agent, nil
	case http.StatusOK:
		// The hub did not create a new agent: it resumed an existing one or a
		// create of that name is in flight. Drain the body so the connection
		// can be reused.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, errAgentExists
	default:
		return nil, newHubError("create agent", resp)
	}
}

// parseNewArgs splits "/new <name> [template=<t>] <task>".
func parseNewArgs(text string) (name, template, task string) {
	fields := strings.Fields(text)
	if len(fields) < 2 {
		return "", "", ""
	}
	name = fields[1]
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), fields[0]))
	rest = strings.TrimSpace(strings.TrimPrefix(rest, name))
	if len(fields) > 2 && strings.HasPrefix(fields[2], "template=") {
		template = strings.TrimPrefix(fields[2], "template=")
		rest = strings.TrimSpace(strings.TrimPrefix(rest, fields[2]))
	}
	return name, template, rest
}

func (h *CommandHandler) handleNew(msg *TGMessage) {
	chatID := msg.Chat.ID
	creator, ok := h.hubClient.(AgentCreator)
	if !ok {
		h.reply(chatID, "Agent creation is not available.")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	mapping, principal, ok := h.requireLinkedSender(ctx, msg)
	if !ok {
		return
	}

	// In a group the project is the group's link; in a DM it is the first argument.
	var projectID, projectSlug string
	text := msg.Text
	if isGroupChat(chatID) {
		link, err := h.store.GetGroupLink(ctx, chatID)
		if err != nil {
			h.log.Error("Failed to get group link", "chat_id", chatID, "error", err)
			h.reply(chatID, "Something went wrong. Please try again.")
			return
		}
		if link == nil {
			h.reply(chatID, "This group is not linked to a project. Use /setup first, or use /new in a direct message.")
			return
		}
		projectID, projectSlug = link.ProjectID, link.ProjectSlug
	} else {
		fields := strings.Fields(text)
		if len(fields) < 3 {
			h.reply(chatID, newUsageFor(h.mode, false))
			return
		}
		projects, err := h.hubClient.ListProjectsForUser(ctx, principal)
		if err != nil {
			h.log.Error("Failed to list projects for /new", "error", err)
			h.reply(chatID, hubErrorText(err, mapping.ScionEmail, "", "Failed to list your projects. Please try again later."))
			return
		}
		for _, p := range projects {
			if strings.EqualFold(fields[1], p.Slug) || strings.EqualFold(fields[1], p.Name) || fields[1] == p.ID {
				projectID, projectSlug = p.ID, p.Slug
				break
			}
		}
		if projectID == "" {
			names := make([]string, 0, len(projects))
			for _, p := range projects {
				names = append(names, p.Slug)
			}
			if len(names) == 0 {
				h.reply(chatID, truncateMessage(fmt.Sprintf("No project %q: you have no projects in Scion (%s).", fields[1], mapping.ScionEmail)))
				return
			}
			h.reply(chatID, truncateMessage(fmt.Sprintf("No project %q among yours: %s", fields[1], strings.Join(names, ", "))))
			return
		}
		text = fields[0] + " " + strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), fields[0])), fields[1]))
	}

	// mode and leadTemplates were resolved and checked by Configure
	// (resolveBotMode); anything else here is refused rather than read as
	// the generic /new.
	mode, leadSpec := h.mode, h.leadTemplates
	if !validBotMode(mode) {
		h.log.Error("Refusing /new: invalid bot mode", "mode", mode)
		h.reply(chatID, "This bot is misconfigured; ask an administrator.")
		return
	}
	var name, template, task, agentRole string
	var defTemplate, broker string
	if mode == modeLead {
		// Lead bot: only "<question>", the project's lead template, broker and role.
		task = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), strings.Fields(text)[0]))
		if task == "" {
			h.reply(chatID, newUsageFor(mode, isGroupChat(chatID)))
			return
		}
		if groupTemplateFor(os.Getenv(groupTemplatesEnv), projectSlug, projectID) != "" && isGroupChat(chatID) {
			h.reply(chatID, groupTemplateHint)
			return
		}
		var ok bool
		template, broker, ok = leadTemplateFor(leadSpec, projectSlug)
		if !ok {
			h.reply(chatID, fmt.Sprintf("Project %s has no lead team.", projectSlug))
			return
		}
		agentRole = "full"
		name = leadAgentName(time.Now())
	} else {
		name, template, task = parseNewArgs(text)
		if name == "" {
			h.reply(chatID, newUsage)
			return
		}
		defTemplate, broker = projectDefaults(os.Getenv(newAgentDefaultsEnv), projectSlug)
		if template == "" {
			template = defTemplate
		}
		// A group of a project with a group template creates only that
		// template, whatever the user asked for.
		if gt := groupTemplateFor(os.Getenv(groupTemplatesEnv), projectSlug, projectID); gt != "" && isGroupChat(chatID) {
			template = gt
		}
		if mode == modeMain && isLeadTemplate(leadSpec, template) {
			h.reply(chatID, "Lead agents start in the lead bot.")
			return
		}
		if mode != "" && looksLikeUUID(template) {
			// The Hub resolves a template by ID before its name, so an ID
			// would pass the name checks above.
			h.reply(chatID, "Use the template name, not its ID.")
			return
		}
		agentRole = templateRole(os.Getenv(templateRolesEnv), template)
		if mode == modeMain && agentRole == "full" {
			agentRole = ""
		}
		brokerSpec := h.templateBrokers
		if brokerSpec == "" {
			brokerSpec = os.Getenv(templateBrokersEnv)
		}
		if b := templateBroker(brokerSpec, template); b != "" {
			broker = b
		}
	}

	slug := api.Slugify(name)
	if slug == "" {
		h.reply(chatID, fmt.Sprintf("%q is not a valid agent name. Use at least one letter or number.", name))
		return
	}

	agents, err := h.hubClient.ListAgents(ctx, projectID, principal)
	if err != nil {
		h.log.Error("Failed to list agents before create", "project_id", projectID, "error", err)
		h.reply(chatID, hubErrorText(err, mapping.ScionEmail, projectSlug, "Failed to check existing agents. Please try again later."))
		return
	}
	for _, a := range agents {
		if a.Slug == slug {
			h.reply(chatID, fmt.Sprintf("An agent named %s already exists in %s. Choose a different name.", slug, projectSlug))
			return
		}
	}

	h.log.Info("Creating agent from Telegram", "slug", slug, "template", template,
		"project_id", projectID, "chat_id", chatID, "on_behalf_of", principal)
	h.reply(chatID, fmt.Sprintf("⏳ Creating agent %s in %s as %s…", slug, projectSlug, mapping.ScionEmail))

	// Creating can take minutes; do not block the update loop.
	// The goroutine is tracked (see startBackground) so a reconfigure or
	// Close does not close the store under it, and Close cancels it.
	done := h.startBackground()
	go func() {
		defer done()
		cctx, ccancel := context.WithTimeout(h.bgCtx, createAgentTimeout)
		defer ccancel()
		agent, err := creator.CreateAgent(cctx, projectID, CreateAgentRequest{Name: slug, Template: template, Task: task, RuntimeBrokerID: broker, Notify: true, AgentRole: agentRole}, principal)
		var he *HubError
		if errors.As(err, &he) && he.Code == "start_outcome_unknown" {
			// The hub stopped waiting for the broker; the agent usually comes up anyway.
			h.log.Warn("Agent start outcome unknown", "slug", slug, "project_id", projectID, "error", err)
			h.rememberCreated(cctx, mapping.TelegramUserID, projectID, slug)
			h.reply(chatID, fmt.Sprintf("⏳ Agent %s in %s is still starting. You will get a message when its state changes.", slug, projectSlug))
			return
		}
		if err != nil {
			h.log.Error("Failed to create agent", "slug", slug, "project_id", projectID, "error", err)
			h.reply(chatID, truncateMessage("❌ "+createErrorText(err, mapping.ScionEmail, projectSlug, slug)))
			return
		}
		if agent == nil {
			h.log.Error("Hub answered the create without an agent", "slug", slug, "project_id", projectID)
			h.reply(chatID, "❌ Failed to create agent "+slug+". Please try again later.")
			return
		}
		h.rememberCreated(cctx, mapping.TelegramUserID, projectID, agent.Slug)
		created := fmt.Sprintf("✅ Agent %s created in %s.\n%s/agents/%s",
			agent.Slug, projectSlug, strings.TrimRight(h.hubClient.HubBaseURL(), "/"), agent.ID)
		h.reply(chatID, created)
		if dm, err := strconv.ParseInt(mapping.TelegramUserID, 10, 64); err == nil && dm != chatID {
			h.reply(dm, created+"\nIt will write to you here. Reply to its messages to answer.")
		}
	}()
}

// handleProjects lists the projects the linked user can see, i.e. the
// <project> values /new accepts in a direct message.
func (h *CommandHandler) handleProjects(msg *TGMessage) {
	chatID := msg.Chat.ID
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if isGroupChat(chatID) {
		// The list names every project the caller can see: not for a group.
		h.reply(chatID, "Use /projects in a direct message.")
		return
	}
	mapping, principal, ok := h.requireLinkedSender(ctx, msg)
	if !ok {
		return
	}
	projects, err := h.hubClient.ListProjectsForUser(ctx, principal)
	if err != nil {
		h.log.Error("Failed to list projects", "error", err)
		h.reply(chatID, hubErrorText(err, mapping.ScionEmail, "", "Failed to list your projects. Please try again later."))
		return
	}
	if len(projects) == 0 {
		h.reply(chatID, "You have no projects in Scion ("+mapping.ScionEmail+").")
		return
	}
	var b strings.Builder
	b.WriteString("Your projects (use the first word in /new):\n")
	for _, p := range projects {
		b.WriteString("• " + p.Slug)
		if p.Name != "" && p.Name != p.Slug {
			b.WriteString(" — " + p.Name)
		}
		b.WriteString("\n")
	}
	h.reply(chatID, truncateMessage(strings.TrimRight(b.String(), "\n")))
}

// rememberCreated makes the creator's DM the chat for the new agent's
// messages and their current DM target. It runs only once the hub accepted the
// create (201 or start_outcome_unknown), so a failed create does not
// misroute the user's next DM. A new agent has no conversation context, so
// until then agent messages already fall back to the user's DM.
func (h *CommandHandler) rememberCreated(ctx context.Context, telegramUserID, projectID, slug string) {
	if h.rememberDM == nil {
		return
	}
	if err := h.rememberDM(ctx, h.store, telegramUserID, projectID, slug); err != nil {
		h.log.Warn("Failed to save DM conversation context", "error", err)
	}
}

// createErrorText is the chat text for a failed create. Hub 4xx errors carry
// the hub's own message; anything else (5xx, transport, decoding) gets a
// generic text so internal hub URLs and host errors are not echoed to chats.
func createErrorText(err error, email, project, slug string) string {
	if errors.Is(err, errAgentExists) {
		return fmt.Sprintf("An agent named %s already exists in %s. Choose a different name.", slug, project)
	}
	generic := "Failed to create agent " + slug + ". Please try again later."
	var he *HubError
	if !errors.As(err, &he) {
		return generic
	}
	if he.isStaleLink() {
		return staleLinkText
	}
	if he.isForbidden() && he.Code == "forbidden" {
		// The hub's create denial carries no denied_action, so hubErrorText
		// has nothing to say; the cause is still the missing permission.
		if t := hubErrorText(err, email, project, ""); t != "" {
			return t
		}
		account := "Your Scion account"
		if email != "" {
			account = fmt.Sprintf("Your Scion account (%s)", email)
		}
		return fmt.Sprintf("%s doesn't have permission to create agents in %s. Ask a project owner.", account, project)
	}
	if he.StatusCode >= 400 && he.StatusCode < 500 && he.Message != "" {
		return he.Message
	}
	return generic
}

// newAgentDefaultsEnv names the optional environment variable that sets the
// template and runtime broker id /new uses per project when the user gives
// none: "project=template:broker-id,project2=template2:broker-id2". Either
// part may be empty to keep the Hub's own default. The key is the project slug.
const newAgentDefaultsEnv = "SCION_TELEGRAM_NEW_AGENT_DEFAULTS"

// projectDefaults parses a newAgentDefaultsEnv value and returns the defaults
// of one project; an empty part (or an unknown project) leaves the Hub's own
// default.
func projectDefaults(spec, project string) (template, broker string) {
	for _, item := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), project) {
			continue
		}
		t, b, _ := strings.Cut(v, ":")
		return strings.TrimSpace(t), strings.TrimSpace(b)
	}
	return "", ""
}

// templateRolesEnv names the optional environment variable that sets the Hub
// agent role requested for agents created from a template:
// "template=role,template2=role2". Roles: none, readonly, baseline, full.
// Template names are matched case-sensitively. A template not listed keeps
// the Hub's default role.
const templateRolesEnv = "SCION_TELEGRAM_TEMPLATE_ROLES"

// templateRole parses a templateRolesEnv value and returns the role of one
// template, or "" when it is not listed. Malformed entries and unknown roles
// are ignored.
func templateRole(spec, template string) string {
	if template == "" {
		return ""
	}
	for _, item := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok || strings.TrimSpace(k) != template {
			continue
		}
		switch role := strings.TrimSpace(v); role {
		case "none", "readonly", "baseline", "full":
			return role
		}
	}
	return ""
}

const (
	// templateBrokersEnv names the optional environment variable that sets the
	// runtime broker requested for agents created from a template:
	// "template=broker,template2=broker2". The plugin config key
	// template_brokers wins over it. The broker is an id, name or slug of a
	// runtime broker; the Hub resolves it. A listed template's broker replaces
	// the project default broker; a template not listed keeps it. Template
	// names are matched case-sensitively.
	templateBrokersEnv = "SCION_TELEGRAM_TEMPLATE_BROKERS"

	// removedTemplateProfilesEnv and removedTemplateProfilesKey are the retired
	// per-template broker profile settings. Hubs no longer have broker
	// profiles, so a leftover setting must stop the plugin instead of being
	// ignored.
	removedTemplateProfilesEnv = "SCION_TELEGRAM_TEMPLATE_PROFILES"
	removedTemplateProfilesKey = "template_profiles"
)

// templateBroker parses a templateBrokersEnv value and returns the broker of
// one template, or "" when it is not listed. Malformed entries and broker
// values containing whitespace are ignored.
func templateBroker(spec, template string) string {
	if template == "" {
		return ""
	}
	for _, item := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok || strings.TrimSpace(k) != template {
			continue
		}
		if b := strings.TrimSpace(v); b != "" && !strings.ContainsAny(b, " \t\r\n") {
			return b
		}
	}
	return ""
}

// checkRemovedTemplateProfiles fails when a retired per-template broker
// profile setting is still present in the plugin config or environment.
func checkRemovedTemplateProfiles(config map[string]string) error {
	if config[removedTemplateProfilesKey] != "" {
		return fmt.Errorf("config key %s was removed: broker profiles no longer exist; use template_brokers (template=broker) instead", removedTemplateProfilesKey)
	}
	if os.Getenv(removedTemplateProfilesEnv) != "" {
		return fmt.Errorf("environment variable %s was removed: broker profiles no longer exist; use template_brokers or %s (template=broker) instead", removedTemplateProfilesEnv, templateBrokersEnv)
	}
	return nil
}

const (
	// modeEnv selects the bot's role: "main" refuses lead templates and never
	// requests role full; "lead" only starts the project's lead agent with
	// role full. Unset keeps the generic behaviour. The plugin config keys
	// mode and lead_templates (one value per plugin instance) win over these env vars.
	modeEnv  = "SCION_TELEGRAM_MODE"
	modeMain = "main"
	modeLead = "lead"

	// leadTemplatesEnv lists the lead template and runtime broker per project:
	// "project=template:broker,project2=template2:broker2". Projects not
	// listed have no lead team.
	leadTemplatesEnv = "SCION_TELEGRAM_LEAD_TEMPLATES"

	leadNewUsage      = "Usage: /new <project> <question>"
	leadNewUsageGroup = "Usage: /new <question>"
)

// validBotMode reports whether mode is a bot mode Configure accepts.
func validBotMode(mode string) bool {
	switch mode {
	case "", modeMain, modeLead:
		return true
	}
	return false
}

// resolveBotMode returns the bot mode and lead templates of a plugin
// instance. Each falls back to its environment variable on its own when its
// config key is empty, and an unknown mode, from either source, is an error,
// so a typo cannot turn a main or lead bot into a generic one.
func resolveBotMode(config map[string]string) (mode, leadTemplates string, err error) {
	mode, src := strings.TrimSpace(config["mode"]), "mode"
	if mode == "" {
		mode, src = strings.TrimSpace(os.Getenv(modeEnv)), modeEnv
	}
	if !validBotMode(mode) {
		return "", "", fmt.Errorf("invalid %s %q: must be %q or %q", src, mode, modeMain, modeLead)
	}
	leadTemplates = config["lead_templates"]
	if strings.TrimSpace(leadTemplates) == "" {
		leadTemplates = os.Getenv(leadTemplatesEnv)
	}
	return mode, leadTemplates, nil
}

// newUsageFor is the /new usage text of a bot mode in a group or a DM.
func newUsageFor(mode string, group bool) string {
	switch {
	case mode == modeLead && group:
		return leadNewUsageGroup
	case mode == modeLead:
		return leadNewUsage
	}
	return newUsage
}

// newHelpLine is the /help line for /new (HTML parse mode).
func newHelpLine(mode string, group bool) string {
	switch {
	case mode == modeLead && group:
		return "/new &lt;question&gt; — Start the project's lead agent\n"
	case mode == modeLead:
		return "/new &lt;project&gt; &lt;question&gt; — Start the project's lead agent; it talks to you here\n"
	case group:
		return "/new &lt;name&gt; [template=&lt;t&gt;] &lt;task&gt; — Create an agent as your Scion account\n"
	}
	return "/new &lt;project&gt; &lt;name&gt; [template=&lt;t&gt;] &lt;task&gt; — Create an agent; it talks to you here\n"
}

// newCommandDescription is the bot command menu entry for /new.
func newCommandDescription(mode string, group bool) string {
	switch {
	case mode == modeLead && group:
		return "Start the lead agent: /new <question>"
	case mode == modeLead:
		return "Start the lead agent: /new <project> <question>"
	case group:
		return "Create an agent: /new <name> [template=<t>] <task>"
	}
	return "Create an agent: /new <project> <name> [template=<t>] <task>"
}

// leadAgentName names a lead agent: the time in base 36 and a random suffix,
// so two /new in the same second do not collide.
func leadAgentName(now time.Time) string {
	var r [3]byte
	_, _ = rand.Read(r[:])
	return fmt.Sprintf("lead-%s-%s", strconv.FormatInt(now.Unix(), 36), hex.EncodeToString(r[:]))
}

// looksLikeUUID reports whether s has the 8-4-4-4-12 hex form of an ID.
func looksLikeUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
				return false
			}
		}
	}
	return true
}

// leadTemplateFor returns the lead template and runtime broker of a project.
func leadTemplateFor(spec, project string) (template, broker string, ok bool) {
	t, b := projectDefaults(spec, project)
	return t, b, t != ""
}

// isLeadTemplate reports whether a template is any project's lead template.
func isLeadTemplate(spec, template string) bool {
	if template == "" {
		return false
	}
	for _, item := range strings.Split(spec, ",") {
		_, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok {
			continue
		}
		t, _, _ := strings.Cut(v, ":")
		if strings.TrimSpace(t) == template {
			return true
		}
	}
	return false
}
