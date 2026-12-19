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
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

const (
	leadTplTTL     = 30 * time.Second
	leadTplErrTTL  = 5 * time.Second
	leadTplMissTTL = 3 * time.Second
)

// leadTplEntry is a project's agent templates by slug, or the lookup failure.
type leadTplEntry struct {
	templates map[string]string
	failed    bool
	at        time.Time
}

// notifyOtherBot reports whether msg is a state-change or input-needed
// notification that belongs to the other bot of a main/lead pair: the lead
// bot delivers only agents created from the project's lead template, the
// main bot skips them. In lead mode a project without a lead template is
// skipped entirely; in main mode it is delivered. Other modes and other
// message types are never filtered. When the agent's template cannot be
// determined the main bot delivers (fail open) and the lead bot skips
// (fail closed).
func (b *TelegramBrokerV2) notifyOtherBot(ctx context.Context, store Store, hub HubClient, msg *messages.StructuredMessage, projectID, agentSlug string) bool {
	if (b.mode != modeMain && b.mode != modeLead) || msg == nil || projectID == "" ||
		(msg.Type != messages.TypeStateChange && msg.Type != messages.TypeInputNeeded) {
		return false
	}
	if agentSlug == "" {
		agentSlug = strings.TrimPrefix(msg.Sender, "agent:")
	}
	if agentSlug == "" {
		return false
	}
	leadTpl, _, ok := leadTemplateFor(b.leadTemplates, b.resolveProjectSlug(ctx, store, projectID))
	if !ok {
		leadTpl, _, ok = leadTemplateFor(b.leadTemplates, projectID)
	}
	if !ok {
		// No lead template: the lead bot shows only its own leads, the main
		// bot delivers as before.
		if b.mode == modeLead {
			b.log.Info("Notification not sent by this bot: project has no lead template",
				"mode", b.mode, "project_id", projectID, "agent", agentSlug, "type", msg.Type)
			return true
		}
		return false
	}

	tpl, known := b.agentTemplate(ctx, store, hub, msg, projectID, agentSlug)
	isLead := known && tpl == leadTpl
	skip := isLead // main: unknown template fails open
	if b.mode == modeLead {
		skip = !isLead // lead: unknown template fails closed
	}
	if skip {
		b.log.Info("Notification not sent by this bot: agent belongs to the other bot",
			"mode", b.mode, "project_id", projectID, "agent", agentSlug, "template", tpl, "type", msg.Type)
	}
	return skip
}

// agentTemplate returns the template of a project's agent, caching the
// project's agent list per (project, principal). A slug missing from a cached
// list triggers one refresh, at most every leadTplMissTTL. known is false
// when the template cannot be determined, including when no principal is
// available (ListAgents is then not called).
func (b *TelegramBrokerV2) agentTemplate(ctx context.Context, store Store, hub HubClient, msg *messages.StructuredMessage, projectID, slug string) (string, bool) {
	principal := b.recipientPrincipal(ctx, store, msg.Recipient, msg.RecipientID)
	if principal == "" {
		return "", false
	}
	return b.agentTemplateAs(ctx, hub, projectID, principal, slug)
}

// agentTemplateAs is agentTemplate for a known principal (also used by the
// group template check, which asks as the group message's sender).
func (b *TelegramBrokerV2) agentTemplateAs(ctx context.Context, hub HubClient, projectID, principal, slug string) (string, bool) {
	key := projectID + "\x00" + principal
	b.leadTplMu.Lock()
	e, ok := b.leadTplCache[key]
	b.leadTplMu.Unlock()
	if ok {
		age := time.Since(e.at)
		switch {
		case e.failed && age < leadTplErrTTL:
			return "", false
		case !e.failed && age < leadTplTTL:
			if tpl, found := e.templates[slug]; found || age < leadTplMissTTL {
				return tpl, found
			}
		}
	}
	e = b.fetchLeadTemplates(ctx, hub, key, projectID, principal)
	if e.failed {
		return "", false
	}
	tpl, found := e.templates[slug]
	return tpl, found
}

func (b *TelegramBrokerV2) fetchLeadTemplates(ctx context.Context, hub HubClient, key, projectID, principal string) leadTplEntry {
	e := leadTplEntry{at: time.Now()}
	var err error
	if hub == nil {
		e.failed = true
	} else {
		var agents []AgentInfo
		agents, err = hub.ListAgents(ctx, projectID, principal)
		if err != nil {
			e.failed = true
		} else {
			e.templates = make(map[string]string, len(agents))
			for _, a := range agents {
				e.templates[a.Slug] = a.Template
			}
		}
	}

	b.leadTplMu.Lock()
	defer b.leadTplMu.Unlock()
	if b.leadTplCache == nil {
		b.leadTplCache = map[string]leadTplEntry{}
		b.leadTplWarn = map[string]bool{}
	}
	b.leadTplCache[key] = e
	if !e.failed {
		delete(b.leadTplWarn, key)
	} else if !b.leadTplWarn[key] {
		b.leadTplWarn[key] = true // log once per outage
		b.log.Warn("Cannot determine agent template for the lead/main notification split",
			"mode", b.mode, "project_id", projectID, "error", err)
	}
	return e
}

// recipientPrincipal returns the "user:<email>" principal of a linked
// "user:<id or email>" recipient, or "" when there is none.
func (b *TelegramBrokerV2) recipientPrincipal(ctx context.Context, store Store, recipient, recipientID string) string {
	val := strings.TrimPrefix(recipient, "user:")
	if store == nil || val == recipient || val == "" {
		return ""
	}
	var m *TelegramUserMapping
	if strings.Contains(val, "@") {
		m, _ = store.GetUserMappingByEmail(ctx, val)
	} else {
		m, _ = store.GetUserMappingByScionUserID(ctx, val)
		if m == nil {
			m, _ = store.GetUserMappingByEmail(ctx, val)
		}
	}
	if m == nil && recipientID != "" {
		// The Hub may rewrite the recipient to a display name.
		m, _ = store.GetUserMappingByScionUserID(ctx, recipientID)
	}
	return linkedUserPrincipal(m)
}
