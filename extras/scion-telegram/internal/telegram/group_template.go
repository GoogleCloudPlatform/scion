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
	"fmt"
	"os"
	"sort"
	"strings"
)

// groupTemplatesKey is the optional plugin config key that fixes, per
// project, the Hub template of the agents a Telegram group may talk to:
// "project=template,project2=template2". The key is the project's Hub slug
// (or ID). For a group linked to a listed project, /new creates the agent with
// that template (a template= argument is ignored) and a group message is
// delivered only to an agent created from it, so a group never reaches
// somebody's personal agent and its memory. Projects not listed, and direct
// messages, are not affected. groupTemplatesEnv is read when the key is not
// set.
const (
	groupTemplatesKey = "group_templates"
	groupTemplatesEnv = "SCION_TELEGRAM_GROUP_TEMPLATES"
)

// groupTemplateHint is the reply to a group message addressed to an agent of
// another template.
const groupTemplateHint = "This group can only talk to its group agent. Create one with: /new [name]"

// groupTemplateUnknownText is the reply when the template of the addressed
// agent cannot be determined (nothing is delivered then).
const groupTemplateUnknownText = "Could not check the agent, please try again later."

// groupTemplateAnswerRefused answers a button pressed in a group for an agent
// the group may not talk to (or whose template could not be checked).
const groupTemplateAnswerRefused = "Not sent: this group can only answer its group agent. Try again later if it is one."

// groupTemplates is the group_templates setting of one configuration, parsed
// by Configure. A nil *groupTemplates means no project has a group template.
// It is not changed after Configure, so readers need no lock.
type groupTemplates struct {
	byKey  map[string]string // lower-cased project slug or ID → template
	slugOf map[string]string // project ID → Hub slug (project_slug_map)
}

// parseGroupTemplates parses a group_templates value. An entry that is not
// project=template, or a project listed twice with different templates, is an
// error: a mistyped rule must not silently leave a group unrestricted.
func parseGroupTemplates(spec string) (*groupTemplates, error) {
	gt := &groupTemplates{byKey: map[string]string{}}
	for _, item := range strings.Split(spec, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		k, v, ok := strings.Cut(item, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("entry %q: want project=template", item)
		}
		lk := strings.ToLower(k)
		if prev, dup := gt.byKey[lk]; dup && prev != v {
			return nil, fmt.Errorf("project %q has two templates", k)
		}
		gt.byKey[lk] = v
	}
	if len(gt.byKey) == 0 {
		return nil, nil
	}
	return gt, nil
}

// resolveGroupTemplates reads group_templates, or groupTemplatesEnv when the
// key is not set. An invalid value is an error (Configure fails).
func resolveGroupTemplates(config map[string]string) (*groupTemplates, error) {
	spec, src := config[groupTemplatesKey], groupTemplatesKey
	if strings.TrimSpace(spec) == "" {
		spec, src = os.Getenv(groupTemplatesEnv), groupTemplatesEnv
	}
	gt, err := parseGroupTemplates(spec)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", src, err)
	}
	return gt, nil
}

// active reports whether some project has a group template.
func (gt *groupTemplates) active() bool { return gt != nil && len(gt.byKey) > 0 }

// of returns the group template of a project, or "" when it has none. The
// project is matched by its Hub slug (from its ID), its ID, then the other
// names given (the name a group link recorded, which /setup takes from the
// project's display name), case-insensitively.
func (gt *groupTemplates) of(projectID string, names ...string) string {
	if !gt.active() {
		return ""
	}
	keys := append([]string{gt.slugOf[projectID], projectID}, names...)
	for _, k := range keys {
		if k == "" {
			continue
		}
		if t, ok := gt.byKey[strings.ToLower(k)]; ok {
			return t
		}
	}
	return ""
}

// String lists the rules, sorted, for the startup log.
func (gt *groupTemplates) String() string {
	if !gt.active() {
		return ""
	}
	rules := make([]string, 0, len(gt.byKey))
	for k, v := range gt.byKey {
		rules = append(rules, k+"="+v)
	}
	sort.Strings(rules)
	return strings.Join(rules, ",")
}

// filterGroupTargets keeps, among the agents a group message resolved to,
// only those created from the group template of the project. It returns the
// allowed slugs, how many were refused for another template and whether the
// template of some agent could not be determined (such an agent is refused:
// fail closed). Without a group template for the project the targets pass
// unchanged.
func (b *TelegramBrokerV2) filterGroupTargets(ctx context.Context, hub HubClient, gt *groupTemplates, projectID, projectSlug, principal string, targets []string) (allowed []string, refused int, unknown bool) {
	want := gt.of(projectID, projectSlug)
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
func (b *TelegramBrokerV2) groupAgentAllowed(ctx context.Context, store Store, hub HubClient, gt *groupTemplates, link *GroupLink, agentSlug, principal string) bool {
	if !gt.active() {
		return true
	}
	if link == nil {
		return false // a group without a link: its project, so its rule, is unknown
	}
	want := gt.of(link.ProjectID, link.ProjectSlug)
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
// have. Direct chats and groups without a template are kept; while some
// project has a group template, a group without a link is dropped.
func (b *TelegramBrokerV2) filterGroupChats(ctx context.Context, store Store, hub HubClient, gt *groupTemplates, chatIDs []int64, agentSlug, principal string) []int64 {
	if store == nil || !gt.active() {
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
		if b.groupAgentAllowed(ctx, store, hub, gt, link, agentSlug, principal) {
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
// removed; onlyUnknown that everything removed was removed because its
// template could not be determined (the Hub lookup failed), not because it
// is another template.
func (b *TelegramBrokerV2) restrictGroupRecipients(ctx context.Context, hub HubClient, gt *groupTemplates, projectID, projectSlug, principal string, targets []string, classified ClassifiedMentions) (_ []string, _ ClassifiedMentions, dropped, onlyUnknown bool) {
	if gt.of(projectID, projectSlug) == "" {
		return targets, classified, false, false
	}
	refusedAny := false
	unknownAny := false
	keep := func(ms []Mention) []Mention {
		out := make([]Mention, 0, len(ms))
		for _, m := range ms {
			if m.Kind != "agent" {
				out = append(out, m)
				continue
			}
			ok, refused, unknown := b.filterGroupTargets(ctx, hub, gt, projectID, projectSlug, principal, []string{m.Name})
			if len(ok) == 1 {
				out = append(out, m)
				continue
			}
			refusedAny = refusedAny || refused > 0
			unknownAny = unknownAny || unknown
		}
		return out
	}
	classified.StartMentions = keep(classified.StartMentions)
	classified.BodyMentions = keep(classified.BodyMentions)
	allowed, refused, unknown := b.filterGroupTargets(ctx, hub, gt, projectID, projectSlug, principal, targets)
	refusedAny = refusedAny || refused > 0
	unknownAny = unknownAny || unknown
	dropped = refusedAny || unknownAny
	return allowed, classified, dropped, unknownAny && !refusedAny
}
