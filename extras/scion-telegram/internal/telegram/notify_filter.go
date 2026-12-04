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

// Per-project choice of the notification statuses that reach Telegram.
//
// The Hub still creates, stores and shows every notification of a
// subscription in its web inbox; only the Telegram card is skipped. Filtering
// here rather than in the subscription's trigger list keeps the Hub's
// per-subscription deduplication (last status seen) fed by every status, so,
// for example, a second question from the same agent after a STALLED is still
// notified.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

// configKeyProjectNotifyStatuses is the plugin config key that holds the
// filter: a JSON object mapping a project slug or ID to the notification
// statuses sent to Telegram for it, e.g.
//
//	{"my-project": ["COMPLETED", "WAITING_FOR_INPUT", "ERROR"]}
//
// A project that is not listed gets every status.
const configKeyProjectNotifyStatuses = "project_notify_statuses"

// projectNotifyFilter maps a lower-cased project slug or ID to the set of
// upper-cased statuses that are sent to Telegram for that project.
type projectNotifyFilter map[string]map[string]bool

// knownNotifyStatuses are the agent statuses the Hub sends notifications for
// today. A status outside this list is accepted (new Hub statuses must not
// break the config) but logged as a warning by Configure, since a typo such as
// "COMPLETE" would otherwise silently mute that status.
var knownNotifyStatuses = map[string]bool{
	"COMPLETED": true, "IDLE": true, "WAITING_FOR_INPUT": true, "LIMITS_EXCEEDED": true,
	"STALLED": true, "ERROR": true, "HARNESS_ERROR": true, "HALTED": true,
	"SUSPENDED": true, "STOPPED": true, "DELETED": true,
}

// parseProjectNotifyFilter parses the project_notify_statuses config value.
// An empty value yields a nil filter (every status is sent). JSON null (for
// the whole value or for a project's list), an empty status string, and two
// project keys that are equal after trimming and lower-casing are rejected,
// so that a misconfiguration fails Configure instead of muting a project.
func parseProjectNotifyFilter(raw string) (projectNotifyFilter, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var m map[string][]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", configKeyProjectNotifyStatuses, err)
	}
	if m == nil {
		return nil, fmt.Errorf("invalid %s: expected a JSON object, got null", configKeyProjectNotifyStatuses)
	}
	f := make(projectNotifyFilter, len(m))
	for project, statuses := range m {
		key := strings.ToLower(strings.TrimSpace(project))
		if key == "" {
			continue
		}
		if statuses == nil {
			return nil, fmt.Errorf("invalid %s: project %q has null instead of a list (use [] to mute it)", configKeyProjectNotifyStatuses, project)
		}
		if _, dup := f[key]; dup {
			return nil, fmt.Errorf("invalid %s: project %q is listed more than once (keys are case-insensitive)", configKeyProjectNotifyStatuses, key)
		}
		allowed := make(map[string]bool, len(statuses))
		for _, s := range statuses {
			s = strings.ToUpper(strings.TrimSpace(s))
			if s == "" {
				return nil, fmt.Errorf("invalid %s: project %q has an empty status", configKeyProjectNotifyStatuses, project)
			}
			allowed[s] = true
		}
		f[key] = allowed
	}
	return f, nil
}

// unknownStatuses returns, sorted, the statuses of the filter that are not in
// knownNotifyStatuses.
func (f projectNotifyFilter) unknownStatuses() []string {
	var out []string
	seen := map[string]bool{}
	for _, allowed := range f {
		for s := range allowed {
			if !knownNotifyStatuses[s] && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	return out
}

// statusesFor returns the allowed statuses for the first of keys that the
// filter lists, and whether one was listed.
func (f projectNotifyFilter) statusesFor(keys ...string) (map[string]bool, bool) {
	for _, key := range keys {
		if key == "" {
			continue
		}
		if allowed, ok := f[strings.ToLower(key)]; ok {
			return allowed, true
		}
	}
	return nil, false
}

// notifySuppressed reports whether msg is a notification card (state change
// or input needed) whose status the project's filter does not send to
// Telegram. Messages without a status, and projects the filter does not
// list, are never suppressed.
func (b *TelegramBrokerV2) notifySuppressed(ctx context.Context, store Store, filter projectNotifyFilter, msg *messages.StructuredMessage, projectID, agentSlug string) bool {
	status := ""
	if msg != nil {
		status = strings.ToUpper(strings.TrimSpace(msg.Status))
	}
	if len(filter) == 0 || msg == nil || status == "" || projectID == "" ||
		(msg.Type != messages.TypeStateChange && msg.Type != messages.TypeInputNeeded) {
		return false
	}
	allowed, ok := filter.statusesFor(b.resolveProjectSlug(ctx, store, projectID), projectID)
	if !ok || allowed[status] {
		return false
	}
	if agentSlug == "" {
		// Hub user notifications arrive on scion.project.<id>.user.<uid>.messages,
		// whose topic carries no agent; the sender does.
		agentSlug = strings.TrimPrefix(msg.Sender, "agent:")
	}
	b.log.Info("Notification not sent to Telegram: status not enabled for the project in "+configKeyProjectNotifyStatuses,
		"project_id", projectID, "agent", agentSlug, "status", msg.Status, "type", msg.Type)
	return true
}
