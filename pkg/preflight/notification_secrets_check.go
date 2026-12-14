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

package preflight

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
)

// NotificationSecretsCheckName is the name of the notification channel secrets
// preflight check.
const NotificationSecretsCheckName = "settings.notification_secrets"

// notificationSecretsCheckTimeout bounds the settings.notification_secrets check.
const notificationSecretsCheckTimeout = 10 * time.Second

// NotificationSecretsCheck returns the settings.notification_secrets check.
// It inspects hub_settings["notifications"] read-only and emits a warning if
// any channel still holds unmigrated plaintext sensitive parameters (for
// example before upgrading to a binary with secret-store migration, or after a
// previous boot failed to reach the secret backend). It never blocks upgrades
// and never includes secret values in findings or logs.
func NotificationSecretsCheck() Check {
	return Check{
		Name:    NotificationSecretsCheckName,
		Timeout: notificationSecretsCheckTimeout,
		Run:     runNotificationSecretsCheck,
	}
}

func runNotificationSecretsCheck(ctx context.Context, env Env) ([]Finding, error) {
	if env.DB == nil {
		return nil, nil
	}
	rows, err := env.DB.HubSettings(ctx, []string{"notifications"})
	if err != nil {
		return nil, readError("hub_settings", err)
	}
	if len(rows) == 0 || len(rows[0].Value) == 0 {
		return nil, nil
	}

	var doc opsettings.NotificationsSettings
	if err := json.Unmarshal(rows[0].Value, &doc); err != nil {
		// Log only the error type, never the error text or raw JSON which may
		// contain plaintext credentials.
		slog.Warn("preflight: hub_settings notifications row could not be decoded", "error_type", fmt.Sprintf("%T", err))
		return []Finding{{
			Code:        NotificationSecretsCheckName + ".malformed",
			Severity:    SeverityWarn,
			Message:     `hub_settings section "notifications" could not be decoded as notification channel settings`,
			Remediation: `Inspect and repair or rewrite server.notification_channels via "scion hub settings set".`,
		}}, nil
	}

	var subjects []string
	unmigratedChannels := 0
	for i, ch := range doc.NotificationChannels {
		paramKeys := make([]string, 0, len(ch.Params))
		for k, v := range ch.Params {
			if v != "" && config.IsSensitiveNotificationParam(ch.Type, k) {
				paramKeys = append(paramKeys, k)
			}
		}
		if len(paramKeys) == 0 {
			continue
		}
		unmigratedChannels++
		sort.Strings(paramKeys)
		label := ch.ID
		if label == "" {
			label = fmt.Sprintf("channel[%d]", i)
		}
		chType := ch.Type
		if chType == "" {
			chType = "unknown"
		}
		for _, k := range paramKeys {
			subjects = append(subjects, fmt.Sprintf("%s(%s):%s", label, chType, k))
		}
	}

	if len(subjects) == 0 {
		return nil, nil
	}

	return []Finding{{
		Code:     NotificationSecretsCheckName + ".plaintext_params",
		Severity: SeverityWarn,
		Message: fmt.Sprintf(
			`hub_settings section "notifications" holds %d unmigrated plaintext sensitive parameter(s) across %d channel(s)`,
			len(subjects), unmigratedChannels,
		),
		Remediation: "Restart the Hub with a reachable secret backend to automatically migrate notification channel secrets into the Hub secret store; if migration failed on a previous boot, check the Hub startup logs for secret-backend errors.",
		Subjects:    subjects,
		Data: map[string]any{
			"channelCount": unmigratedChannels,
			"paramCount":   len(subjects),
		},
	}}, nil
}
