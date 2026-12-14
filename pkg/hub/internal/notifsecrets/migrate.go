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

package notifsecrets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

const (
	migrateUpdatedBy   = "system:notif-secret-migrate"
	migrateMaxAttempts = 3
)

// MigrateStoredChannels performs an idempotent, fail-closed startup migration
// of hub_settings["notifications"]: any channel missing an ID is assigned a
// UUIDv4 and any plaintext sensitive params are written to hs under ScopeHub +
// SecretTypeInternal before stripping them from hub_settings and recording
// their versions in SecretVersions.
//
// If any secret write fails, hub_settings["notifications"] is left untouched so
// the next startup can retry without losing channel configuration. On
// store.ErrRevisionConflict (multi-replica boot convergence), it retries up to
// migrateMaxAttempts times.
//
// Returns (true, nil) when hub_settings["notifications"] was updated, or
// (false, nil) when no migration was needed.
func MigrateStoredChannels(ctx context.Context, settingStore store.HubSettingStore, hs HubSecretStore, log *slog.Logger) (bool, error) {
	if log == nil {
		log = slog.Default()
	}
	if settingStore == nil {
		return false, nil
	}

	var lastErr error
	for attempt := 0; attempt < migrateMaxAttempts; attempt++ {
		migrated, err := migrateStoredChannelsOnce(ctx, settingStore, hs, log)
		if !errors.Is(err, store.ErrRevisionConflict) {
			return migrated, err
		}
		lastErr = err
		log.Info("notification channel secret migration: settings changed concurrently; rereading", "attempt", attempt+1)
	}
	return false, lastErr
}

func migrateStoredChannelsOnce(ctx context.Context, settingStore store.HubSettingStore, hs HubSecretStore, log *slog.Logger) (bool, error) {
	existing, err := settingStore.GetHubSetting(ctx, "notifications")
	if errors.Is(err, store.ErrNotFound) || existing == nil {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading notifications hub setting: %w", err)
	}

	var doc opsettings.NotificationsSettings
	if len(existing.Value) == 0 {
		return false, nil
	}
	if err := json.Unmarshal(existing.Value, &doc); err != nil {
		return false, fmt.Errorf("decoding notifications hub setting: %w", err)
	}
	if len(doc.NotificationChannels) == 0 {
		return false, nil
	}

	if !channelsNeedMigration(doc.NotificationChannels) {
		return false, nil
	}

	versions := cloneSecretVersions(doc.SecretVersions)
	migratedChannels := make([]config.V1NotificationChannelConfig, len(doc.NotificationChannels))
	seenIDs := make(map[string]bool, len(doc.NotificationChannels))
	// Reserve valid existing unique IDs first so newly assigned IDs cannot collide.
	for _, ch := range doc.NotificationChannels {
		if ch.ID != "" && ValidChannelID(ch.ID) && !seenIDs[ch.ID] {
			seenIDs[ch.ID] = true
		}
	}

	usedIDs := make(map[string]bool, len(doc.NotificationChannels))
	var createdForNewIDs []SecretRef
	migratedSecretCount := 0

	for i, ch := range doc.NotificationChannels {
		cp := cloneChannel(ch)
		brandNewID := false
		if cp.ID == "" || !ValidChannelID(cp.ID) || usedIDs[cp.ID] {
			cp.ID = uuid.NewString()
			brandNewID = true
		}
		usedIDs[cp.ID] = true
		seenIDs[cp.ID] = true

		cleanParams := make(map[string]string)
		paramKeys := sortedMapKeys(cp.Params)
		for _, k := range paramKeys {
			if k == "" {
				continue
			}
			v := cp.Params[k]
			if !IsSensitiveParam(cp.Type, k) {
				cleanParams[k] = v
				continue
			}
			if v == "" {
				continue
			}
			if v == MaskedValue {
				ver := versions[cp.ID][k]
				if ver <= 0 {
					if foundVer, ok := lookupSecretVersion(ctx, hs, cp.ID, k); ok {
						ver = foundVer
					}
				}
				if ver > 0 {
					if versions[cp.ID] == nil {
						versions[cp.ID] = make(map[string]int)
					}
					versions[cp.ID][k] = ver
				} else {
					log.Warn("notification channel migration: skipping masked placeholder with no stored secret",
						"channel_id", cp.ID,
						"channel_type", cp.Type,
						"param_key", k,
					)
				}
				continue
			}

			ver, setErr := SetParam(ctx, hs, cp.ID, cp.Type, k, v, migrateUpdatedBy, versions[cp.ID][k])
			if setErr != nil {
				log.Error("notification channel secret migration failed; leaving hub_settings untouched for retry",
					"channel_id", cp.ID,
					"channel_type", cp.Type,
					"param_key", k,
					"error", setErr,
				)
				DeleteOrphans(ctx, hs, createdForNewIDs)
				return false, fmt.Errorf("migrating notification channel %q param %q: %w", cp.ID, k, setErr)
			}
			if versions[cp.ID] == nil {
				versions[cp.ID] = make(map[string]int)
			}
			versions[cp.ID][k] = ver
			migratedSecretCount++
			if brandNewID {
				createdForNewIDs = append(createdForNewIDs, SecretRef{
					ChannelID: cp.ID,
					ParamKey:  k,
				})
			}
		}

		if len(cleanParams) > 0 {
			cp.Params = cleanParams
		} else {
			cp.Params = nil
		}
		migratedChannels[i] = cp
	}

	nextDoc := opsettings.NotificationsSettings{
		NotificationChannels: migratedChannels,
	}
	if len(versions) > 0 {
		nextDoc.SecretVersions = versions
	}
	raw, err := json.Marshal(nextDoc)
	if err != nil {
		DeleteOrphans(ctx, hs, createdForNewIDs)
		return false, fmt.Errorf("marshaling migrated notifications setting: %w", err)
	}
	if errs := opsettings.Validate("notifications", raw); len(errs) > 0 {
		DeleteOrphans(ctx, hs, createdForNewIDs)
		return false, fmt.Errorf("validating migrated notifications setting: %v", errs)
	}

	if _, err := settingStore.UpsertHubSetting(ctx, "notifications", raw, migrateUpdatedBy, existing.Revision, existing.Origin); err != nil {
		DeleteOrphans(ctx, hs, createdForNewIDs)
		return false, err
	}

	log.Info("Migrated notification channel secrets to Hub secret store",
		"channels", len(migratedChannels),
		"secrets", migratedSecretCount,
	)
	return true, nil
}

// ExtractSeedDoc extracts sensitive notification channel parameters from a
// bootstrap settings document (settings.yaml / SCION_SEED_*) into hs before
// hub_settings["notifications"] is written, returning the stripped document
// with deterministic channel IDs and SecretVersions populated.
//
// Repeated boots with an unchanged bootstrap document produce identical channel
// IDs, skip SecretBackend.Set when the stored secret already matches, and emit
// a semantically identical JSON document so syncHubSettings skips writing.
//
// Fail-closed: if any secret write fails, an error is returned and the caller
// must not write the unstripped bootstrap document into hub_settings.
func ExtractSeedDoc(ctx context.Context, hs HubSecretStore, bootstrapDoc json.RawMessage, existingValue json.RawMessage, log *slog.Logger) (json.RawMessage, error) {
	if log == nil {
		log = slog.Default()
	}
	if len(bootstrapDoc) == 0 {
		return bootstrapDoc, nil
	}

	var doc opsettings.NotificationsSettings
	if err := json.Unmarshal(bootstrapDoc, &doc); err != nil {
		return nil, fmt.Errorf("decoding notifications seed document: %w", err)
	}
	if len(doc.NotificationChannels) == 0 {
		return bootstrapDoc, nil
	}

	var existingDoc opsettings.NotificationsSettings
	if len(existingValue) > 0 {
		_ = json.Unmarshal(existingValue, &existingDoc)
	}

	// Reserve explicit valid IDs first so deterministic generated IDs never
	// collide with an operator-supplied channel ID in the same file.
	reservedIDs := make(map[string]bool, len(doc.NotificationChannels))
	for _, ch := range doc.NotificationChannels {
		if ch.ID != "" && ValidChannelID(ch.ID) {
			reservedIDs[ch.ID] = true
		}
	}

	usedIDs := make(map[string]bool, len(doc.NotificationChannels))
	versions := make(map[string]map[string]int)
	strippedChannels := make([]config.V1NotificationChannelConfig, len(doc.NotificationChannels))
	var newlyCreated []SecretRef
	extractedParams := 0
	writtenParams := 0

	for i, ch := range doc.NotificationChannels {
		cp := cloneChannel(ch)
		if cp.ID == "" || !ValidChannelID(cp.ID) || usedIDs[cp.ID] {
			cp.ID = DeterministicSeedChannelID(i, cp.Type, reservedIDs, usedIDs)
		}
		usedIDs[cp.ID] = true
		reservedIDs[cp.ID] = true

		cleanParams := make(map[string]string)
		paramKeys := sortedMapKeys(cp.Params)
		for _, k := range paramKeys {
			if k == "" {
				continue
			}
			v := cp.Params[k]
			if !IsSensitiveParam(cp.Type, k) {
				cleanParams[k] = v
				continue
			}
			if v == "" {
				continue
			}
			if v == MaskedValue {
				ver := existingDoc.SecretVersions[cp.ID][k]
				if ver <= 0 {
					if foundVer, ok := lookupSecretVersion(ctx, hs, cp.ID, k); ok {
						ver = foundVer
					}
				}
				if ver > 0 {
					if versions[cp.ID] == nil {
						versions[cp.ID] = make(map[string]int)
					}
					versions[cp.ID][k] = ver
				} else {
					log.Warn("notification channel seed extraction: skipping masked placeholder with no stored secret",
						"channel_id", cp.ID,
						"channel_type", cp.Type,
						"param_key", k,
					)
				}
				continue
			}

			extractedParams++
			prevVer := existingDoc.SecretVersions[cp.ID][k]

			// Avoid secret-backend version churn on repeated restarts when the
			// stored secret already holds the exact bootstrap value.
			existingVal, loadErr := LoadParam(ctx, hs, cp.ID, k)
			if loadErr == nil && existingVal == v {
				ver := prevVer
				if ver <= 0 {
					ver = currentSecretVersion(ctx, hs, cp.ID, k)
				}
				if versions[cp.ID] == nil {
					versions[cp.ID] = make(map[string]int)
				}
				versions[cp.ID][k] = ver
				continue
			}

			ver, setErr := SetParam(ctx, hs, cp.ID, cp.Type, k, v, "seed", prevVer)
			if setErr != nil {
				log.Error("notification channel seed secret extraction failed; skipping notifications sync",
					"channel_id", cp.ID,
					"channel_type", cp.Type,
					"param_key", k,
					"error", setErr,
				)
				DeleteOrphans(ctx, hs, newlyCreated)
				return nil, fmt.Errorf("seeding notification channel %q param %q: %w", cp.ID, k, setErr)
			}
			if loadErr != nil && errors.Is(loadErr, store.ErrNotFound) {
				newlyCreated = append(newlyCreated, SecretRef{
					ChannelID: cp.ID,
					ParamKey:  k,
				})
			}
			if versions[cp.ID] == nil {
				versions[cp.ID] = make(map[string]int)
			}
			versions[cp.ID][k] = ver
			writtenParams++
		}

		if len(cleanParams) > 0 {
			cp.Params = cleanParams
		} else {
			cp.Params = nil
		}
		strippedChannels[i] = cp
	}

	nextDoc := opsettings.NotificationsSettings{
		NotificationChannels: strippedChannels,
	}
	if len(versions) > 0 {
		nextDoc.SecretVersions = versions
	}
	raw, err := json.Marshal(nextDoc)
	if err != nil {
		DeleteOrphans(ctx, hs, newlyCreated)
		return nil, fmt.Errorf("marshaling stripped notifications seed document: %w", err)
	}
	if errs := opsettings.Validate("notifications", raw); len(errs) > 0 {
		DeleteOrphans(ctx, hs, newlyCreated)
		return nil, fmt.Errorf("validating stripped notifications seed document: %v", errs)
	}

	if extractedParams > 0 {
		log.Info("extracted notification channel secrets from bootstrap config to Hub secret store — remove plaintext notification secrets from settings.yaml once managed in the Hub",
			"channels", len(strippedChannels),
			"secrets_extracted", extractedParams,
			"secrets_written", writtenParams,
		)
	}
	return json.RawMessage(raw), nil
}

// DeterministicSeedChannelID derives a stable, valid channel ID
// (^[a-z0-9][a-z0-9-]{0,62}$) for a seeded channel that omits id in
// settings.yaml. Repeated boots from the same settings.yaml produce the same
// IDs so secret versions do not churn.
func DeterministicSeedChannelID(idx int, channelType string, reservedIDs, usedIDs map[string]bool) string {
	sanitized := sanitizeSeedType(channelType)
	base := "seed-" + strconv.Itoa(idx) + "-" + sanitized
	if len(base) > 63 {
		base = strings.TrimRight(base[:63], "-")
	}
	if !reservedIDs[base] && !usedIDs[base] && ValidChannelID(base) {
		return base
	}
	sum := sha256.Sum256([]byte(strconv.Itoa(idx) + "|" + channelType))
	suffix := hex.EncodeToString(sum[:6])
	prefix := "seed-" + strconv.Itoa(idx) + "-"
	candidate := prefix + suffix
	for n := 1; reservedIDs[candidate] || usedIDs[candidate]; n++ {
		candidate = prefix + suffix + "-" + strconv.Itoa(n)
	}
	return candidate
}

func sanitizeSeedType(channelType string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(channelType) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "ch"
	}
	if len(s) > 32 {
		s = strings.TrimRight(s[:32], "-")
		if s == "" {
			return "ch"
		}
	}
	return s
}

func channelsNeedMigration(channels []config.V1NotificationChannelConfig) bool {
	seen := make(map[string]bool, len(channels))
	for _, ch := range channels {
		if ch.ID == "" || !ValidChannelID(ch.ID) || seen[ch.ID] {
			return true
		}
		seen[ch.ID] = true
		for k, v := range ch.Params {
			if IsSensitiveParam(ch.Type, k) && v != "" {
				return true
			}
		}
	}
	return false
}

func lookupSecretVersion(ctx context.Context, hs HubSecretStore, channelID, paramKey string) (int, bool) {
	key, err := SecretKey(channelID, paramKey)
	if err != nil {
		return 0, false
	}
	if hs.Backend != nil {
		meta, err := hs.Backend.GetMeta(ctx, key, store.ScopeHub, hs.HubID)
		if err != nil || meta == nil || meta.SecretType != store.SecretTypeInternal {
			return 0, false
		}
		if meta.Version > 0 {
			return meta.Version, true
		}
		return 1, true
	}
	if hs.Store != nil {
		sec, err := hs.Store.GetSecret(ctx, key, store.ScopeHub, hs.HubID)
		if err != nil || sec == nil || sec.SecretType != store.SecretTypeInternal {
			return 0, false
		}
		if sec.Version > 0 {
			return sec.Version, true
		}
		return 1, true
	}
	return 0, false
}

func currentSecretVersion(ctx context.Context, hs HubSecretStore, channelID, paramKey string) int {
	if ver, ok := lookupSecretVersion(ctx, hs, channelID, paramKey); ok {
		return ver
	}
	return 1
}

func cloneSecretVersions(src map[string]map[string]int) map[string]map[string]int {
	out := make(map[string]map[string]int, len(src))
	for chID, m := range src {
		cp := make(map[string]int, len(m))
		for k, v := range m {
			if v > 0 {
				cp[k] = v
			}
		}
		if len(cp) > 0 {
			out[chID] = cp
		}
	}
	return out
}

func sortedMapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
