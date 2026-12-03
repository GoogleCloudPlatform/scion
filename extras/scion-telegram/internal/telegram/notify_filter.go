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

// parseProjectNotifyFilter parses the project_notify_statuses config value.
// An empty value yields a nil filter (every status is sent).
func parseProjectNotifyFilter(raw string) (projectNotifyFilter, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var m map[string][]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", configKeyProjectNotifyStatuses, err)
	}
	f := make(projectNotifyFilter, len(m))
	for project, statuses := range m {
		key := strings.ToLower(strings.TrimSpace(project))
		if key == "" {
			continue
		}
		allowed := make(map[string]bool, len(statuses))
		for _, s := range statuses {
			if s = strings.ToUpper(strings.TrimSpace(s)); s != "" {
				allowed[s] = true
			}
		}
		f[key] = allowed
	}
	return f, nil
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
	if len(filter) == 0 || msg == nil || msg.Status == "" || projectID == "" ||
		(msg.Type != messages.TypeStateChange && msg.Type != messages.TypeInputNeeded) {
		return false
	}
	allowed, ok := filter.statusesFor(b.resolveProjectSlug(ctx, store, projectID), projectID)
	if !ok || allowed[strings.ToUpper(msg.Status)] {
		return false
	}
	b.log.Info("Notification not sent to Telegram: status not enabled for the project in "+configKeyProjectNotifyStatuses,
		"project_id", projectID, "agent", agentSlug, "status", msg.Status, "type", msg.Type)
	return true
}
