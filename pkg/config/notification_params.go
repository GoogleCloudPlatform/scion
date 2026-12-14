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

package config

// nonSensitiveNotificationParams is the closed per-channel-type allowlist of
// V1NotificationChannelConfig.Params keys that are safe to persist in
// plaintext in hub_settings and return unmasked on GET / CLI dry-run diffs.
// Any key not explicitly listed here fails closed into the Hub secret store.
var nonSensitiveNotificationParams = map[string]map[string]bool{
	"webhook": {
		"method": true,
	},
	"slack": {
		"channel":           true,
		"mention_on_urgent": true,
	},
	"discord": {
		"mention_on_urgent": true,
		"username":          true,
		"avatar_url":        true,
	},
	"teams": {
		"app_id":          true,
		"tenant_id":       true,
		"conversation_id": true,
		"service_url":     true,
	},
	"email": {
		"host":     true,
		"port":     true,
		"from":     true,
		"to":       true,
		"username": true,
	},
}

// IsSensitiveNotificationParam reports whether paramKey on channelType must be
// stored in the Hub secret store and masked on GET / dry-run diffs. It fails
// closed: only keys explicitly present in the per-type non-sensitive allowlist
// return false.
func IsSensitiveNotificationParam(channelType, paramKey string) bool {
	allowed, ok := nonSensitiveNotificationParams[channelType]
	if !ok {
		return true
	}
	return !allowed[paramKey]
}
