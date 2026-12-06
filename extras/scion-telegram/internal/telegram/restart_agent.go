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

// /restart restarts an agent as the linked Scion user
// (X-Scion-On-Behalf-Of), like /new. The hub enforces the agent RBAC for that
// user. A restart keeps the agent's workspace and reconnects its tools (MCP).

import (
	"context"
	"fmt"
	"net/http"
	neturl "net/url"
	"strings"
	"time"
)

// restartAgentTimeout bounds a restart: it stops and starts the container.
const restartAgentTimeout = 5 * time.Minute

const restartUsage = "Usage: /restart <agent> (in a group linked to a project)\n" +
	"or /restart <project> <agent> (in a direct message)."

// AgentRestarter is implemented by hub clients that can restart agents.
type AgentRestarter interface {
	RestartAgent(ctx context.Context, projectID, agentID, onBehalfOf string) error
}

func (c *httpHubClient) RestartAgent(ctx context.Context, projectID, agentID, onBehalfOf string) error {
	endpoint := fmt.Sprintf("%s/api/v1/projects/%s/agents/%s/restart", c.hubURL,
		neturl.PathEscape(projectID), neturl.PathEscape(agentID))
	httpReq, err := http.NewRequestWithContext(ctx, "POST", endpoint, nil)
	if err != nil {
		return fmt.Errorf("restart agent request: %w", err)
	}
	setOnBehalfOf(httpReq, onBehalfOf)
	if err := c.signRequest(httpReq); err != nil {
		return fmt.Errorf("sign request: %w", err)
	}
	// The shared client has a short timeout; a restart needs the long one.
	client := &http.Client{Timeout: restartAgentTimeout, Transport: c.httpClient.Transport}
	resp, err := client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("restart agent request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return newHubError("restart agent", resp)
	}
	return nil
}

// parseRestartArgs returns the project (DM only) and the agent of "/restart ...".
func parseRestartArgs(text string, group bool) (project, agent string, ok bool) {
	fields := strings.Fields(text)
	if group && len(fields) == 2 {
		return "", fields[1], true
	}
	if !group && len(fields) == 3 {
		return fields[1], fields[2], true
	}
	return "", "", false
}

func (h *CommandHandler) handleRestart(msg *TGMessage) {
	chatID := msg.Chat.ID
	restarter, ok := h.hubClient.(AgentRestarter)
	if !ok {
		h.reply(chatID, "Agent restart is not available.")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	mapping, principal, ok := h.requireLinkedSender(ctx, msg)
	if !ok {
		return
	}
	group := isGroupChat(chatID)
	project, name, ok := parseRestartArgs(msg.Text, group)
	if !ok {
		h.reply(chatID, restartUsage)
		return
	}

	var projectID, projectSlug string
	if group {
		link, err := h.store.GetGroupLink(ctx, chatID)
		if err != nil || link == nil {
			h.reply(chatID, "This group is not linked to a project. Use /setup first, or use /restart in a direct message.")
			return
		}
		projectID, projectSlug = link.ProjectID, link.ProjectSlug
	} else {
		projects, err := h.hubClient.ListProjectsForUser(ctx, principal)
		if err != nil {
			h.reply(chatID, hubErrorText(err, mapping.ScionEmail, "", "Failed to list your projects. Please try again later."))
			return
		}
		for _, p := range projects {
			if project == p.Slug || project == p.Name || project == p.ID {
				projectID, projectSlug = p.ID, p.Slug
				break
			}
		}
		if projectID == "" {
			h.reply(chatID, fmt.Sprintf("No project %q among yours. /projects lists them.", project))
			return
		}
	}

	agents, err := h.hubClient.ListAgents(ctx, projectID, principal)
	if err != nil {
		h.reply(chatID, hubErrorText(err, mapping.ScionEmail, projectSlug, "Failed to list agents. Please try again later."))
		return
	}
	var agentID string
	for _, a := range agents {
		if a.Slug == name || a.ID == name {
			agentID, name = a.ID, a.Slug
			break
		}
	}
	if agentID == "" {
		h.reply(chatID, fmt.Sprintf("No agent %s in %s. /agents lists them.", name, projectSlug))
		return
	}

	h.log.Info("Restarting agent from Telegram", "slug", name, "project_id", projectID, "chat_id", chatID, "on_behalf_of", principal)
	h.reply(chatID, fmt.Sprintf("⏳ Restarting agent %s in %s…", name, projectSlug))
	go func() {
		rctx, rcancel := context.WithTimeout(context.Background(), restartAgentTimeout)
		defer rcancel()
		if err := restarter.RestartAgent(rctx, projectID, agentID, principal); err != nil {
			h.log.Error("Failed to restart agent", "slug", name, "project_id", projectID, "error", err)
			h.reply(chatID, "❌ "+hubErrorText(err, mapping.ScionEmail, projectSlug, "Failed to restart agent "+name+": "+err.Error()))
			return
		}
		h.reply(chatID, fmt.Sprintf("✅ Agent %s in %s restarted. It continues its task in the same workspace.", name, projectSlug))
	}()
}
