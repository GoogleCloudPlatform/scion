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

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

// ErrSettingNotWritable is matched (errors.Is) by every error that
// ValidateSettingWrite returns. A key rejected
// this way would otherwise be accepted and then never read at the layer
// it was written to.
var ErrSettingNotWritable = errors.New("setting cannot be written")

// SettingNotWritableError reports a settings key that cannot be written at
// the requested layer, and why. It never carries the value being written,
// so it is safe to print for credential keys.
type SettingNotWritableError struct {
	Key    string
	Reason string
}

func (e *SettingNotWritableError) Error() string {
	return fmt.Sprintf("setting %q cannot be written: %s", e.Key, e.Reason)
}

// Is makes errors.Is(err, ErrSettingNotWritable) true.
func (e *SettingNotWritableError) Is(target error) bool {
	return target == ErrSettingNotWritable
}

// Reasons for the keys that have no place in a v1 settings file. The v1
// structs have no field for them (V1HubClientConfig has no token, apiKey or
// lastSyncedAt; VersionedSettings has no bucket section), so a write could
// only ever be dropped.
const (
	reasonHubCredential = `hub credentials are not stored in settings files; use "scion hub auth login" to store them`
	reasonHubSyncState  = "sync state is not stored in settings files; scion records it itself"
	reasonNoBucket      = "settings files have no bucket section"
	reasonGlobalOnly    = "project settings do not read this key; use --global to write it to the global settings file"
	reasonHubConnection = "hub connections are kept in the broker credential store, not in settings files; 'scion broker deregister' removes a legacy entry from the global settings"
)

// settingsNotStoredKeys are rejected at every layer.
var settingsNotStoredKeys = map[string]string{
	"hub.token":        reasonHubCredential,
	"hub.apiKey":       reasonHubCredential,
	"hub.lastSyncedAt": reasonHubSyncState,
	"bucket.provider":  reasonNoBucket,
	"bucket.name":      reasonNoBucket,
	"bucket.prefix":    reasonNoBucket,
}

// projectWriteAllowed reports whether key may be written to a project-tier
// settings file. It resolves versionedSettingKeys aliases (such as
// hub.brokerId -> server.broker.broker_id) before checking projectTierAllowed.
func projectWriteAllowed(key string) bool {
	if projectkeys.IsProjectIDConfigKey(key) || projectkeys.IsHubProjectIDConfigKey(key) {
		return true
	}
	lower := strings.ToLower(key)
	if lower == "cli.update" || strings.HasPrefix(lower, "cli.update.") {
		return false
	}
	root := rootOfKey(key)
	if sk, ok := versionedSettingKeys[key]; ok && len(sk.path) > 0 {
		root = sk.path[0]
	}
	return projectTierAllowed(root)
}

// settingsNotStoredRoot and every key under it are rejected at every
// layer: hub_connections is read from a settings file (and removed on
// deregister) but not written; each hub's connection lives in the broker
// credential store (ptone/scion#3493).
const settingsNotStoredRoot = "hub_connections"

// ValidateSettingWrite reports whether key may be written to a settings
// file at the given layer (global true for the global settings file, false
// for a project's own settings). It does no I/O, so UpdateSetting calls it
// before any read, lock or legacy-format migration: a rejected key leaves
// the file exactly as it was. The returned error matches
// ErrSettingNotWritable and does not contain the value.
//
// It covers keys whose write would be accepted and then never read at
// that layer, and the non-project keys the writer does not know (refused
// as unknown at either layer, so no layer hint points at a key no layer
// accepts). Other keys the writer does not know are still rejected later
// as unknown.
func ValidateSettingWrite(key string, global bool) error {
	if reason, ok := settingsNotStoredKeys[key]; ok {
		return &SettingNotWritableError{Key: key, Reason: reason}
	}
	if key == settingsNotStoredRoot || strings.HasPrefix(key, settingsNotStoredRoot+".") {
		return &SettingNotWritableError{Key: key, Reason: reasonHubConnection}
	}
	if !projectWriteAllowed(key) {
		// The hint to use --global is only for a key the writer accepts
		// there. Any other non-project key is unknown at both layers, and is
		// refused as such here, before any I/O (ptone/scion#5481).
		if _, ok := versionedSettingKeys[key]; !ok {
			return fmt.Errorf("unknown or complex setting key: %s", key)
		}
		if !global {
			return &SettingNotWritableError{Key: key, Reason: reasonGlobalOnly}
		}
	}
	return nil
}

// IsSecretSettingKey reports whether a settings key names a credential
// (token, secret, password or API key), whose value must not be printed.
func IsSecretSettingKey(key string) bool {
	return isSecretKey(key)
}

// ValidateSettingValue rejects a value a setting does not accept, before any
// settings file is read or written. An empty value (which clears the key) is
// always accepted, except for a boolean key, which takes the spellings of
// util.ParseBool only.
func ValidateSettingValue(key, value string) error {
	if versionedSettingKeys[key].isBool {
		if _, ok := util.ParseBool(value); !ok {
			return fmt.Errorf("%s %q: must be true or false", key, value)
		}
	}
	if value == "" {
		return nil
	}
	switch key {
	case "image_tag":
		return ValidateImageTag(value)
	case "cli.mode":
		switch value {
		case "human", "agent":
			return nil
		case "assistant":
			return fmt.Errorf("cli.mode %q: the assistant mode has been removed; use human or agent", value)
		default:
			return fmt.Errorf("cli.mode %q: must be human or agent", value)
		}
	case "cli.update.source":
		switch value {
		case "github", "hub", "custom_url":
			return nil
		default:
			return fmt.Errorf("cli.update.source %q: must be github, hub, or custom_url", value)
		}
	case "cli.update.channel":
		switch value {
		case "stable", "preview", "nightly":
			return nil
		default:
			return fmt.Errorf("cli.update.channel %q: must be stable, preview, or nightly", value)
		}
	case "cli.update.github_repo":
		return ValidateCLIUpdateGitHubRepo(value)
	case "cli.update.pin":
		return ValidateCLIUpdatePin(value)
	}
	return nil
}

// canonicalSettingValue returns a value ValidateSettingValue accepted in the
// form the settings writers read: "true" or "false" for a boolean key, and the
// value itself for any other key.
func canonicalSettingValue(key, value string) string {
	if versionedSettingKeys[key].isBool {
		if b, ok := util.ParseBool(value); ok {
			return strconv.FormatBool(b)
		}
	}
	return value
}
