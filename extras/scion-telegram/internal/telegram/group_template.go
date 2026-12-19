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

import (
	"context"
	"os"
	"strings"
)

// groupTemplatesEnv names the optional environment variable that fixes, per
// project, the Hub template of the agents a Telegram group may talk to:
// "project=template,project2=template2". The key is the project slug (or ID).
// For a group linked to a listed project, /new creates the agent with that
// template (a template= argument is ignored) and a group message is delivered
// only to an agent created from it, so a group never reaches somebody's
// personal agent and its memory. Projects not listed, and direct messages,
// are not affected.
const groupTemplatesEnv = "SCION_TELEGRAM_GROUP_TEMPLATES"

// groupTemplateHint is the reply to a group message addressed to an agent of
// another template.
const groupTemplateHint = "This group can only talk to its group agent. Create one with: /new [name]"

// groupTemplateUnknownText is the reply when the template of the addressed
// agent cannot be determined (nothing is delivered then).
const groupTemplateUnknownText = "Could not check the agent, please try again later."

// groupTemplateFor parses a groupTemplatesEnv value and returns the group
// template of the project (matched by slug or ID, case-insensitively), or ""
// when the project has none.
func groupTemplateFor(spec string, projectKeys ...string) string {
	for _, item := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			continue
		}
		for _, pk := range projectKeys {
			if pk != "" && strings.EqualFold(k, pk) {
				if t := strings.TrimSpace(v); t != "" {
					return t
				}
			}
		}
	}
	return ""
}

// filterGroupTargets keeps, among the agents a group message resolved to,
// only those created from the group template of the project. It returns the
// allowed slugs, how many were refused for another template and whether the
// template of some agent could not be determined (such an agent is refused:
// fail closed). Without a group template for the project the targets pass
// unchanged.
func (b *TelegramBrokerV2) filterGroupTargets(ctx context.Context, hub HubClient, projectID, projectSlug, principal string, targets []string) (allowed []string, refused int, unknown bool) {
	want := groupTemplateFor(os.Getenv(groupTemplatesEnv), projectSlug, projectID)
	if want == "" {
		return targets, 0, false
	}
	for _, slug := range targets {
		tpl, known := b.agentTemplateAs(ctx, hub, projectID, principal, slug)
		switch {
		case !known:
			unknown = true
		case tpl != want:
			refused++
		default:
			allowed = append(allowed, slug)
		}
	}
	return allowed, refused, unknown
}

// groupTemplateOf returns the group template of a project (by slug or ID),
// or "" when the project has none.
func groupTemplateOf(projectSlug, projectID string) string {
	return groupTemplateFor(os.Getenv(groupTemplatesEnv), projectSlug, projectID)
}

// filterAgentsByTemplate keeps the agents created from the group template.
// With want == "" the list is returned unchanged. An agent whose template the
// Hub did not report is dropped (fail closed).
func filterAgentsByTemplate(agents []AgentInfo, want string) []AgentInfo {
	if want == "" {
		return agents
	}
	out := make([]AgentInfo, 0, len(agents))
	for _, a := range agents {
		if a.Template == want {
			out = append(out, a)
		}
	}
	return out
}

// groupAgentAllowed reports whether an agent may reach, or be reached from,
// the group chat of link: always when the group's project has no group
// template, otherwise only when the agent was created from it. The template
// is asked as principal, else as the user who linked the group, else as the
// plugin itself; an unknown template is not allowed (fail closed).
func (b *TelegramBrokerV2) groupAgentAllowed(ctx context.Context, store Store, hub HubClient, link *GroupLink, agentSlug, principal string) bool {
	if link == nil {
		return true
	}
	want := groupTemplateOf(link.ProjectSlug, link.ProjectID)
	if want == "" {
		return true
	}
	if agentSlug == "" {
		return false
	}
	if principal == "" && store != nil && link.LinkedBy != "" {
		if m, err := store.GetUserMapping(ctx, link.LinkedBy); err == nil {
			principal = linkedUserPrincipal(m)
		}
	}
	tpl, known := b.agentTemplateAs(ctx, hub, link.ProjectID, principal, agentSlug)
	return known && tpl == want
}

// filterGroupChats drops, from the chats an agent message is about to be sent
// to, the groups whose project has a group template that the agent does not
// have. Direct chats and groups without a template are kept.
func (b *TelegramBrokerV2) filterGroupChats(ctx context.Context, store Store, hub HubClient, chatIDs []int64, agentSlug, principal string) []int64 {
	if store == nil || os.Getenv(groupTemplatesEnv) == "" {
		return chatIDs
	}
	out := make([]int64, 0, len(chatIDs))
	for _, id := range chatIDs {
		if !isGroupChat(id) {
			out = append(out, id)
			continue
		}
		link, err := store.GetGroupLink(ctx, id)
		if err != nil {
			b.log.Warn("Cannot check the group template of a chat", "chat_id", id, "error", err)
			continue
		}
		if link == nil || b.groupAgentAllowed(ctx, store, hub, link, agentSlug, principal) {
			out = append(out, id)
			continue
		}
		b.log.Info("Agent message not sent to a group of another template", "chat_id", id, "agent", agentSlug)
	}
	return out
}

// restrictGroupRecipients is the last check before a group message is
// delivered: it keeps, among the primary targets and the body-mentioned
// agents, only those of the group template. dropped says that something was
// removed.
func (b *TelegramBrokerV2) restrictGroupRecipients(ctx context.Context, hub HubClient, projectID, projectSlug, principal string, targets []string, classified ClassifiedMentions) ([]string, ClassifiedMentions, bool) {
	if groupTemplateOf(projectSlug, projectID) == "" {
		return targets, classified, false
	}
	dropped := false
	keep := func(ms []Mention) []Mention {
		out := make([]Mention, 0, len(ms))
		for _, m := range ms {
			if m.Kind != "agent" {
				out = append(out, m)
				continue
			}
			if ok, _, _ := b.filterGroupTargets(ctx, hub, projectID, projectSlug, principal, []string{m.Name}); len(ok) == 1 {
				out = append(out, m)
			} else {
				dropped = true
			}
		}
		return out
	}
	classified.StartMentions = keep(classified.StartMentions)
	classified.BodyMentions = keep(classified.BodyMentions)
	allowed, refused, unknown := b.filterGroupTargets(ctx, hub, projectID, projectSlug, principal, targets)
	if refused > 0 || unknown {
		dropped = true
	}
	return allowed, classified, dropped
}
