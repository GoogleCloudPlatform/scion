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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// HubSecretStore abstracts the Hub's secret storage for notification channels,
// supporting both SecretBackend (LocalBackend, GCPBackend) and the bare-store
// fallback when Backend == nil.
type HubSecretStore struct {
	Backend       secret.SecretBackend
	Store         store.SecretStore
	HubID         string
	Cipher        *secret.ValueCipher
	OpenHubSecret func(ctx context.Context, stored string) (string, error)
}

// SecretRef identifies one notification channel secret by (ChannelID, ParamKey).
type SecretRef struct {
	ChannelID string
	ParamKey  string
}

// SecretWrite describes a single sensitive parameter value to persist in the
// Hub secret store.
type SecretWrite struct {
	ChannelID       string
	ChannelType     string
	ParamKey        string
	Value           string
	PrevVersion     int
	BrandNewChannel bool
}

// PUTPlan holds the validated, side-effect-free plan for updating the
// "notifications" section on PUT /api/v1/admin/server-config.
type PUTPlan struct {
	StrippedChannels []config.V1NotificationChannelConfig
	KeptVersions     map[string]map[string]int
	Writes           []SecretWrite
	Orphans          []SecretRef
}

// ValidationError signals a client-correctable request error (HTTP 400)
// during notification channel PUT planning.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string {
	return e.Message
}

// SetParam writes one sensitive notification channel parameter to the Hub
// secret store under ScopeHub + SecretTypeInternal and returns its stored
// version (>= 1).
func SetParam(ctx context.Context, hs HubSecretStore, channelID, channelType, paramKey, value, userID string, prevVersion int) (int, error) {
	key, err := SecretKey(channelID, paramKey)
	if err != nil {
		return 0, err
	}
	desc := SecretDescription(channelType, paramKey)

	if hs.Backend != nil {
		_, meta, err := hs.Backend.Set(ctx, &secret.SetSecretInput{
			Name:          key,
			Value:         value,
			SecretType:    store.SecretTypeInternal,
			Scope:         store.ScopeHub,
			ScopeID:       hs.HubID,
			Description:   desc,
			InjectionMode: "as_needed",
			CreatedBy:     userID,
			UpdatedBy:     userID,
		})
		if err != nil {
			return 0, err
		}
		if meta != nil && meta.Version > prevVersion {
			return meta.Version, nil
		}
		if meta != nil && meta.Version > 0 && prevVersion == 0 {
			return meta.Version, nil
		}
		return max(prevVersion+1, 1), nil
	}

	if hs.Store == nil {
		return 0, fmt.Errorf("notification secret store unavailable")
	}

	stored := value
	if hs.Cipher != nil && hs.Cipher.Managed() {
		sealed, err := hs.Cipher.Encrypt(value)
		if err != nil {
			return 0, err
		}
		stored = sealed
	}
	nextVer := max(prevVersion+1, 1)
	sec := &store.Secret{
		ID:             uuid.NewString(),
		Key:            key,
		EncryptedValue: stored,
		Scope:          store.ScopeHub,
		ScopeID:        hs.HubID,
		SecretType:     store.SecretTypeInternal,
		Description:    desc,
		Version:        nextVer,
		CreatedBy:      userID,
		UpdatedBy:      userID,
	}
	if _, err := hs.Store.UpsertSecret(ctx, sec); err != nil {
		return 0, err
	}
	if sec.Version > prevVersion {
		return sec.Version, nil
	}
	return nextVer, nil
}

// LoadParam loads one sensitive notification channel parameter from the Hub
// secret store, verifying that the record's SecretType is SecretTypeInternal.
func LoadParam(ctx context.Context, hs HubSecretStore, channelID, paramKey string) (string, error) {
	key, err := SecretKey(channelID, paramKey)
	if err != nil {
		return "", err
	}

	if sb := hs.Backend; sb != nil {
		meta, err := sb.GetMeta(ctx, key, store.ScopeHub, hs.HubID)
		if err != nil {
			return "", err
		}
		if meta == nil || meta.SecretType != store.SecretTypeInternal {
			return "", store.ErrNotFound
		}
		sv, err := sb.Get(ctx, key, store.ScopeHub, hs.HubID)
		if err != nil {
			return "", err
		}
		return sv.Value, nil
	}

	if hs.Store == nil {
		return "", store.ErrNotFound
	}
	sec, err := hs.Store.GetSecret(ctx, key, store.ScopeHub, hs.HubID)
	if err != nil {
		return "", err
	}
	if sec == nil || sec.SecretType != store.SecretTypeInternal {
		return "", store.ErrNotFound
	}
	stored, err := hs.Store.GetSecretValue(ctx, key, store.ScopeHub, hs.HubID)
	if err != nil {
		return "", err
	}
	if hs.OpenHubSecret != nil {
		return hs.OpenHubSecret(ctx, stored)
	}
	return stored, nil
}

// DeleteParam deletes one sensitive notification channel parameter from the
// Hub secret store. Missing secrets are treated as already deleted.
func DeleteParam(ctx context.Context, hs HubSecretStore, channelID, paramKey string) error {
	key, err := SecretKey(channelID, paramKey)
	if err != nil {
		return err
	}

	if hs.Backend != nil {
		err := hs.Backend.Delete(ctx, key, store.ScopeHub, hs.HubID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if hs.Store != nil {
		err := hs.Store.DeleteSecret(ctx, key, store.ScopeHub, hs.HubID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	return nil
}

// SynthesizeMaskedParams returns a deep copy of channels with MaskedValue
// synthesized into Params[k] for every sensitive parameter recorded in
// secretVersions[ch.ID]. The input slice and its maps are never mutated.
func SynthesizeMaskedParams(channels []config.V1NotificationChannelConfig, secretVersions map[string]map[string]int) []config.V1NotificationChannelConfig {
	if channels == nil {
		return nil
	}
	out := make([]config.V1NotificationChannelConfig, len(channels))
	for i, ch := range channels {
		cp := cloneChannel(ch)
		if cp.ID != "" {
			if vers := secretVersions[cp.ID]; len(vers) > 0 {
				if cp.Params == nil {
					cp.Params = make(map[string]string, len(vers))
				}
				for k, v := range vers {
					if v > 0 {
						cp.Params[k] = MaskedValue
					}
				}
			}
		}
		out[i] = cp
	}
	return out
}

// PlanPUT validates incoming notification channels against storedChannels and
// storedVersions, assigns missing IDs, resolves masked placeholders, and
// produces a PUTPlan without performing any secret-store or DB writes.
func PlanPUT(
	incoming []config.V1NotificationChannelConfig,
	storedChannels []config.V1NotificationChannelConfig,
	storedVersions map[string]map[string]int,
) (*PUTPlan, error) {
	storedByID := make(map[string]config.V1NotificationChannelConfig, len(storedChannels))
	for _, sc := range storedChannels {
		if sc.ID != "" {
			storedByID[sc.ID] = sc
		}
	}

	// Build what GET showed for storedChannels so ID-less clients echoing a
	// pre-ID masked payload can still match via the legacy matcher.
	shown := SynthesizeMaskedParams(storedChannels, storedVersions)
	for i := range shown {
		for k, v := range shown[i].Params {
			if v != "" && IsSensitiveParam(shown[i].Type, k) {
				shown[i].Params[k] = MaskedValue
			}
		}
	}

	// First pass: validate/assign IDs and record legacy matches.
	normalized := make([]config.V1NotificationChannelConfig, len(incoming))
	legacyMatch := make(map[int]config.V1NotificationChannelConfig)
	legacyUsed := make(map[int]bool)
	seenIDs := make(map[string]bool, len(incoming))

	for i, ch := range incoming {
		cp := cloneChannel(ch)
		if cp.ID != "" {
			if !ValidChannelID(cp.ID) {
				return nil, &ValidationError{
					Message: fmt.Sprintf("server.notification_channels[%d].id %q is invalid; must match ^[a-z0-9][a-z0-9-]{0,62}$", i, cp.ID),
				}
			}
			if seenIDs[cp.ID] {
				return nil, &ValidationError{
					Message: fmt.Sprintf("server.notification_channels[%d].id %q is duplicated", i, cp.ID),
				}
			}
			seenIDs[cp.ID] = true
		} else if channelHasMaskedParam(&cp) {
			j := matchStoredChannelLegacy(incoming, shown, i)
			if j < 0 || legacyUsed[j] {
				return nil, &ValidationError{
					Message: fmt.Sprintf("server.notification_channels[%d] (type %q) has masked params but does not match a stored channel; include the channel id or send all sensitive params in clear", i, cp.Type),
				}
			}
			legacyUsed[j] = true
			if storedChannels[j].ID != "" {
				if seenIDs[storedChannels[j].ID] {
					return nil, &ValidationError{
						Message: fmt.Sprintf("server.notification_channels[%d] (type %q) matches stored channel %q which is already present", i, cp.Type, storedChannels[j].ID),
					}
				}
				cp.ID = storedChannels[j].ID
				seenIDs[cp.ID] = true
			} else {
				cp.ID = uuid.NewString()
				seenIDs[cp.ID] = true
			}
			legacyMatch[i] = storedChannels[j]
		} else {
			cp.ID = uuid.NewString()
			seenIDs[cp.ID] = true
		}
		normalized[i] = cp
	}

	plan := &PUTPlan{
		StrippedChannels: make([]config.V1NotificationChannelConfig, len(normalized)),
		KeptVersions:     make(map[string]map[string]int),
	}
	plannedWriteKeys := make(map[SecretRef]bool)

	// Second pass: classify params, validate masked placeholders, build writes.
	for i, ch := range normalized {
		storedCh, hasStored := storedByID[ch.ID]
		if !hasStored {
			if lm, ok := legacyMatch[i]; ok {
				storedCh = lm
				hasStored = true
			}
		}

		cleanParams := make(map[string]string)
		kept := make(map[string]int)

		// Iterate params in sorted order for deterministic validation errors and writes.
		paramKeys := make([]string, 0, len(ch.Params))
		for k := range ch.Params {
			paramKeys = append(paramKeys, k)
		}
		sort.Strings(paramKeys)

		for _, k := range paramKeys {
			if k == "" {
				return nil, &ValidationError{
					Message: fmt.Sprintf("server.notification_channels[%d].params contains an empty parameter key", i),
				}
			}
			v := ch.Params[k]
			if !IsSensitiveParam(ch.Type, k) {
				if v == MaskedValue {
					if !hasStored || storedCh.Type != ch.Type || storedCh.Params[k] != MaskedValue {
						return nil, &ValidationError{
							Message: fmt.Sprintf("server.notification_channels[%d].params.%s cannot be the masked placeholder %q; send the real value", i, k, MaskedValue),
						}
					}
				}
				cleanParams[k] = v
				continue
			}

			// Sensitive parameter (or unknown key, fail-closed).
			switch v {
			case MaskedValue:
				if !hasStored || storedCh.Type != ch.Type {
					return nil, &ValidationError{
						Message: fmt.Sprintf("server.notification_channels[%d].params.%s is the masked placeholder %q but channel id %q (type %q) does not match a stored channel of the same type; send the real value", i, k, MaskedValue, ch.ID, ch.Type),
					}
				}
				if ver := storedVersions[ch.ID][k]; ver > 0 {
					kept[k] = ver
				} else if inlineVal := storedCh.Params[k]; inlineVal != "" && inlineVal != MaskedValue {
					// Legacy pre-migration inline secret: migrate into secret store.
					plan.Writes = append(plan.Writes, SecretWrite{
						ChannelID:       ch.ID,
						ChannelType:     ch.Type,
						ParamKey:        k,
						Value:           inlineVal,
						PrevVersion:     0,
						BrandNewChannel: storedCh.ID == "",
					})
					plannedWriteKeys[SecretRef{ChannelID: ch.ID, ParamKey: k}] = true
				} else {
					return nil, &ValidationError{
						Message: fmt.Sprintf("server.notification_channels[%d].params.%s is the masked placeholder %q but no secret is stored for this parameter; send the real value", i, k, MaskedValue),
					}
				}
			case "":
				// Cleared secret: omit from stripped params and kept versions.
			default:
				plan.Writes = append(plan.Writes, SecretWrite{
					ChannelID:       ch.ID,
					ChannelType:     ch.Type,
					ParamKey:        k,
					Value:           v,
					PrevVersion:     storedVersions[ch.ID][k],
					BrandNewChannel: !hasStored,
				})
				plannedWriteKeys[SecretRef{ChannelID: ch.ID, ParamKey: k}] = true
			}
		}

		stripped := config.V1NotificationChannelConfig{
			ID:               ch.ID,
			Type:             ch.Type,
			FilterTypes:      ch.FilterTypes,
			FilterUrgentOnly: ch.FilterUrgentOnly,
		}
		if len(cleanParams) > 0 {
			stripped.Params = cleanParams
		}
		plan.StrippedChannels[i] = stripped
		if len(kept) > 0 {
			plan.KeptVersions[ch.ID] = kept
		}
	}

	// Third pass: identify orphaned secrets to delete post-commit.
	for storedID, paramMap := range storedVersions {
		for paramKey, ver := range paramMap {
			if ver <= 0 {
				continue
			}
			ref := SecretRef{ChannelID: storedID, ParamKey: paramKey}
			if !seenIDs[storedID] {
				plan.Orphans = append(plan.Orphans, ref)
				continue
			}
			if plan.KeptVersions[storedID][paramKey] > 0 || plannedWriteKeys[ref] {
				continue
			}
			plan.Orphans = append(plan.Orphans, ref)
		}
	}

	sort.Slice(plan.Writes, func(i, j int) bool {
		if plan.Writes[i].ChannelID != plan.Writes[j].ChannelID {
			return plan.Writes[i].ChannelID < plan.Writes[j].ChannelID
		}
		return plan.Writes[i].ParamKey < plan.Writes[j].ParamKey
	})
	sort.Slice(plan.Orphans, func(i, j int) bool {
		if plan.Orphans[i].ChannelID != plan.Orphans[j].ChannelID {
			return plan.Orphans[i].ChannelID < plan.Orphans[j].ChannelID
		}
		return plan.Orphans[i].ParamKey < plan.Orphans[j].ParamKey
	})

	return plan, nil
}

// ExtractAndStore executes plan.Writes against hs and returns the resulting
// NotificationsSettings document (stripped channels + SecretVersions) plus the
// list of secrets created for brand-new channels (for rollback if the
// subsequent hub_settings write fails).
func ExtractAndStore(ctx context.Context, hs HubSecretStore, plan *PUTPlan, userID string) (*opsettings.NotificationsSettings, []SecretRef, error) {
	versions := make(map[string]map[string]int, len(plan.KeptVersions))
	for chID, m := range plan.KeptVersions {
		cp := make(map[string]int, len(m))
		for k, v := range m {
			cp[k] = v
		}
		versions[chID] = cp
	}

	var createdForNewChannels []SecretRef
	for _, w := range plan.Writes {
		ver, err := SetParam(ctx, hs, w.ChannelID, w.ChannelType, w.ParamKey, w.Value, userID, w.PrevVersion)
		if err != nil {
			// Best-effort rollback of any secrets created for brand-new channels in this call.
			DeleteOrphans(ctx, hs, createdForNewChannels)
			return nil, nil, fmt.Errorf("store notification channel %q param %q: %w", w.ChannelID, w.ParamKey, err)
		}
		if w.BrandNewChannel {
			createdForNewChannels = append(createdForNewChannels, SecretRef{
				ChannelID: w.ChannelID,
				ParamKey:  w.ParamKey,
			})
		}
		if versions[w.ChannelID] == nil {
			versions[w.ChannelID] = make(map[string]int)
		}
		versions[w.ChannelID][w.ParamKey] = ver
	}

	doc := &opsettings.NotificationsSettings{
		NotificationChannels: plan.StrippedChannels,
	}
	if len(versions) > 0 {
		doc.SecretVersions = versions
	}
	return doc, createdForNewChannels, nil
}

// DeleteOrphans performs best-effort deletion of orphaned notification channel
// secrets. Failures are logged with channel_id, param_key, and error (never
// secret values) without failing the caller.
func DeleteOrphans(ctx context.Context, hs HubSecretStore, refs []SecretRef) {
	for _, ref := range refs {
		if err := DeleteParam(ctx, hs, ref.ChannelID, ref.ParamKey); err != nil {
			slog.Warn("notification channel secret cleanup failed",
				"channel_id", ref.ChannelID,
				"param_key", ref.ParamKey,
				"error", err,
			)
		}
	}
}

func cloneChannel(ch config.V1NotificationChannelConfig) config.V1NotificationChannelConfig {
	cp := ch
	if ch.Params != nil {
		cp.Params = make(map[string]string, len(ch.Params))
		for k, v := range ch.Params {
			cp.Params[k] = v
		}
	}
	if ch.FilterTypes != nil {
		cp.FilterTypes = append([]string(nil), ch.FilterTypes...)
	}
	return cp
}

func channelHasMaskedParam(ch *config.V1NotificationChannelConfig) bool {
	for _, v := range ch.Params {
		if v == MaskedValue {
			return true
		}
	}
	return false
}

// matchStoredChannelLegacy mirrors the pre-ID matchStoredChannel rule for
// ID-less clients echoing a masked channel:
//  1. Position match when the whole list matches shown (ignoring stored IDs).
//  2. Otherwise the unique shown channel of the same type matching incoming[i]
//     (ignoring stored IDs).
func matchStoredChannelLegacy(incoming, shown []config.V1NotificationChannelConfig, i int) int {
	stripID := func(ch config.V1NotificationChannelConfig) config.V1NotificationChannelConfig {
		ch.ID = ""
		return ch
	}
	if len(incoming) == len(shown) {
		unchanged := true
		for j := range incoming {
			if !jsonEqual(stripID(incoming[j]), stripID(shown[j])) {
				unchanged = false
				break
			}
		}
		if unchanged {
			return i
		}
	}
	found := -1
	for j := range shown {
		if shown[j].Type != incoming[i].Type {
			continue
		}
		if found >= 0 {
			return -1
		}
		found = j
	}
	if found < 0 || !jsonEqual(stripID(incoming[i]), stripID(shown[found])) {
		return -1
	}
	return found
}

func jsonEqual(a, b any) bool {
	if a == nil || b == nil {
		return false
	}
	ab, err1 := json.Marshal(a)
	bb, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		return false
	}
	var av, bv any
	if json.Unmarshal(ab, &av) != nil || json.Unmarshal(bb, &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}
