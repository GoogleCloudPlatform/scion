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

// Package notifsecrets manages Hub secret-store persistence, key naming,
// sensitive-parameter classification, and masked-placeholder handling for
// notification channels (ptone/scion#387).
package notifsecrets

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
)

// MaskedValue is the placeholder returned by GET /api/v1/admin/server-config
// for configured sensitive notification channel parameters.
const MaskedValue = "********"

// channelIDPattern constrains notification channel IDs to lowercase ASCII
// alphanumeric characters and hyphens (1–63 chars, no underscores), so
// standard UUIDv4 values and readable slugs are valid while "__" remains a
// strictly injective delimiter in both DB keys and GCP Secret Manager IDs.
var channelIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// safeParamKeyPattern matches built-in and simple lowercase param keys that
// can be embedded directly in the secret key without hashing.
var safeParamKeyPattern = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// nonSensitiveParams is the closed per-channel-type allowlist of parameters
// that are safe to persist in plaintext in hub_settings and return unmasked
// on GET. Any key not explicitly listed here fails closed into the secret
// store.
var nonSensitiveParams = map[string]map[string]bool{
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

// ValidChannelID reports whether id conforms to the channel ID grammar
// (^[a-z0-9][a-z0-9-]{0,62}$).
func ValidChannelID(id string) bool {
	return channelIDPattern.MatchString(id)
}

// IsSensitiveParam reports whether paramKey on channelType must be stored in
// the Hub secret store and masked on GET. It fails closed: only keys
// explicitly present in the per-type non-sensitive allowlist return false.
func IsSensitiveParam(channelType, paramKey string) bool {
	allowed, ok := nonSensitiveParams[channelType]
	if !ok {
		return true
	}
	return !allowed[paramKey]
}

// SecretKey derives the collision-free Hub-scoped secret key for (channelID,
// paramKey). Because channelID forbids underscores and GCP Secret Manager
// preserves both '-' and '_', the double-underscore delimiter "__" is strictly
// injective across both LocalBackend and GCPBackend.
func SecretKey(channelID, paramKey string) (string, error) {
	if !ValidChannelID(channelID) {
		return "", fmt.Errorf("invalid notification channel id %q", channelID)
	}
	if paramKey == "" {
		return "", fmt.Errorf("notification channel %q: empty param key", channelID)
	}
	if safeParamKeyPattern.MatchString(paramKey) {
		return "notif_channel__" + channelID + "__" + paramKey, nil
	}
	sum := sha256.Sum256([]byte(paramKey))
	return "notif_channel__" + channelID + "__k-" + hex.EncodeToString(sum[:8]), nil
}

// SecretDescription returns non-sensitive description metadata for a stored
// notification channel secret. It never includes secret values or host paths.
func SecretDescription(channelType, paramKey string) string {
	return fmt.Sprintf("Notification channel secret (%s/%s)", channelType, paramKey)
}
