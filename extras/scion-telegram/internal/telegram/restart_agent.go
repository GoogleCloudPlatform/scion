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
// (X-Scion-On-Behalf-Of). The hub enforces the agent RBAC for that
// user. A restart keeps the agent's workspace and reconnects its tools (MCP).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
// RestartAgent returns the hub's warnings from a 2xx response; when there are
// any, the hub did not necessarily restart the agent (for example, it is
// already launching).
type AgentRestarter interface {
	RestartAgent(ctx context.Context, projectID, agentID, onBehalfOf string) (warnings []string, err error)
}

func (c *httpHubClient) RestartAgent(ctx context.Context, projectID, agentID, onBehalfOf string) ([]string, error) {
	endpoint := fmt.Sprintf("%s/api/v1/projects/%s/agents/%s/restart", c.hubURL,
		neturl.PathEscape(projectID), neturl.PathEscape(agentID))
	httpReq, err := http.NewRequestWithContext(ctx, "POST", endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("restart agent request: %w", err)
	}
	setOnBehalfOf(httpReq, onBehalfOf)
	if err := c.signRequest(httpReq); err != nil {
		return nil, fmt.Errorf("sign request: %w", err)
	}
	// The shared client has a short timeout; a restart needs the long one.
	client := &http.Client{Timeout: restartAgentTimeout, Transport: c.httpClient.Transport}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("restart agent request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, newHubError("restart agent", resp)
	}
	var out struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil && !errors.Is(err, io.EOF) {
		// The restart itself succeeded; an unreadable body only loses warnings.
		return nil, nil
	}
	return out.Warnings, nil
}

// restartErrorText maps a failed restart to a short chat reply without
// internal details; the full error is logged by the caller.
func restartErrorText(err error, email, project, agent string) string {
	fallback := "Failed to restart agent " + agent + ". Please try again later."
	var he *HubError
	if errors.As(err, &he) {
		switch he.StatusCode {
		case http.StatusForbidden:
			fallback = fmt.Sprintf("You don't have permission to restart agent %s in %s. Ask a project owner.", agent, project)
		case http.StatusNotFound:
			fallback = fmt.Sprintf("Agent %s was not found in %s. It may have been deleted.", agent, project)
		case http.StatusConflict:
			fallback = fmt.Sprintf("Agent %s cannot be restarted right now. Try again in a moment.", agent)
		}
	}
	return hubErrorText(err, email, project, fallback)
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
		if err != nil {
			h.log.Error("Failed to get group link", "chat_id", chatID, "error", err)
			h.reply(chatID, "Something went wrong. Please try again.")
			return
		}
		if link == nil || !link.Active {
			h.reply(chatID, "This group is not linked to a project. Use /setup first, or use /restart in a direct message.")
			return
		}
		projectID, projectSlug = link.ProjectID, link.ProjectSlug
		if projectSlug == "" {
			projectSlug = projectID
		}
	} else {
		projects, err := h.hubClient.ListProjectsForUser(ctx, principal)
		if err != nil {
			h.reply(chatID, hubErrorText(err, mapping.ScionEmail, "", "Failed to list your projects. Please try again later."))
			return
		}
		for _, p := range projects {
			if strings.EqualFold(project, p.Slug) || strings.EqualFold(project, p.Name) || project == p.ID {
				projectID, projectSlug = p.ID, p.Slug
				if projectSlug == "" {
					projectSlug = p.ID
				}
				break
			}
		}
		if projectID == "" {
			h.reply(chatID, fmt.Sprintf("No project %q among yours. Use your Scion project slug (see /status for linked groups).", project))
			return
		}
	}

	agents, err := h.hubClient.ListAgents(ctx, projectID, principal)
	if err != nil {
		h.reply(chatID, hubErrorText(err, mapping.ScionEmail, projectSlug, "Failed to list agents. Please try again later."))
		return
	}
	if group {
		agents = filterAgentsByTemplate(agents, h.groupTemplates.of(projectID, projectSlug)) // group template: only its agents
	}
	var agentID string
	for _, a := range agents {
		if strings.EqualFold(a.Slug, name) || a.ID == name {
			agentID, name = a.ID, a.Slug
			if name == "" {
				name = a.ID
			}
			break
		}
	}
	if agentID == "" {
		msg := fmt.Sprintf("No agent %s in %s.", name, projectSlug)
		if group {
			msg += " /agents lists them."
		}
		h.reply(chatID, msg)
		return
	}

	h.log.Info("Restarting agent from Telegram", "slug", name, "project_id", projectID, "chat_id", chatID, "on_behalf_of", principal)
	h.reply(chatID, fmt.Sprintf("⏳ Restarting agent %s in %s…", name, projectSlug))
	go func() {
		rctx, rcancel := context.WithTimeout(context.Background(), restartAgentTimeout)
		defer rcancel()
		warnings, err := restarter.RestartAgent(rctx, projectID, agentID, principal)
		if err != nil {
			h.log.Error("Failed to restart agent", "slug", name, "project_id", projectID, "error", err)
			h.reply(chatID, "❌ "+restartErrorText(err, mapping.ScionEmail, projectSlug, name))
			return
		}
		if len(warnings) > 0 {
			h.log.Warn("Agent restart returned warnings", "slug", name, "project_id", projectID, "warnings", warnings)
			h.reply(chatID, fmt.Sprintf("⚠️ Agent %s in %s: %s", name, projectSlug, strings.Join(warnings, "; ")))
			return
		}
		h.reply(chatID, fmt.Sprintf("✅ Agent %s in %s restarted in the same workspace (new session).", name, projectSlug))
	}()
}
