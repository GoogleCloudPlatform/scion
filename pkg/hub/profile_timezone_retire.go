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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"sort"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// The runtime-profile timezone (profiles.<name>.timezone) was removed. Agent
// container TZ comes from the agent's pinned timezone, a storage-scope TZ
// environment variable, then agent_defaults.default_timezone, then UTC. This
// file holds the two places that still know the old key exists: the admin
// PUT rejection, and the one-time startup step that retires stored values.

// profileTimezoneRetireUpdatedBy is the hub_settings updated_by value for
// writes made by the retirement step.
const profileTimezoneRetireUpdatedBy = "system:profile-timezone-retire"

// profileTimezoneRetireAttempts bounds reruns after a revision conflict
// (another hub replica writing the same section at the same time).
const profileTimezoneRetireAttempts = 3

// removedProfileTimezoneMessage is the 422 text for a request that still
// sends profiles.<name>.timezone.
func removedProfileTimezoneMessage(profile string) string {
	return fmt.Sprintf("profiles.%s.timezone was removed; set agent_defaults.default_timezone, or a hub/broker-scope TZ environment variable", profile)
}

// removedProfileTimezoneInBody returns the first profile name (in sorted
// order) whose object in the request body's "profiles" map has a "timezone"
// key, whatever its value (including "" and null).
func removedProfileTimezoneInBody(rawBody []byte) (string, bool) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &top); err != nil {
		return "", false
	}
	profilesRaw, ok := top["profiles"]
	if !ok {
		return "", false
	}
	var profiles map[string]json.RawMessage
	if err := json.Unmarshal(profilesRaw, &profiles); err != nil {
		return "", false
	}
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(profiles[name], &fields); err != nil {
			continue
		}
		if _, ok := fields[config.LegacyProfileTimezoneKey]; ok {
			return name, true
		}
	}
	return "", false
}

// rejectRemovedProfileTimezone writes a 422 and returns true when the raw
// admin server-config body sets profiles.<name>.timezone. Both PUT handlers
// call it: their typed decode would otherwise drop the key silently and an
// old client would believe it had saved a zone.
func rejectRemovedProfileTimezone(w http.ResponseWriter, rawBody []byte) bool {
	name, ok := removedProfileTimezoneInBody(rawBody)
	if !ok {
		return false
	}
	writeSettingsFieldError(w, "profiles."+name+".timezone", removedProfileTimezoneMessage(name))
	return true
}

// ProfileTimezoneRetireInput describes where the retirement step looks.
type ProfileTimezoneRetireInput struct {
	// DBTier is true when hub_settings is authoritative for agent_defaults
	// (postgres). When true, a copied timezone writes agent_defaults as
	// managed in hub_settings. When false (SQLite) and ops is non-nil,
	// stored profiles.<name>.timezone keys are still stripped, and a copied
	// timezone is written into settings.yaml (default_timezone) with the
	// comment-preserving editor so settings.yaml keeps owning agent_defaults
	// (unless agent_defaults is already managed in the DB).
	DBTier bool
	// File is the raw scan of the global settings file. Its profile values
	// count only while the hub_settings profiles row is seeded from that
	// file (the seed extraction no longer carries them).
	File config.SettingsFileProfileTimezoneScan
	// SettingsDir is the directory containing settings.yaml for in-place
	// edits on SQLite hubs. If empty, falls back to filepath.Dir(File.Path)
	// when File.Path is set.
	SettingsDir string
}

// profileTZDecision is the outcome of the design's five-case table for one
// set of legacy values.
type profileTZDecision struct {
	// copyZone is the value to copy into default_timezone, or "".
	copyZone string
	// action describes what happens to one legacy value.
	action func(value string) string
}

// decideProfileTimezones applies the table. def is the current
// default_timezone; zones is every legacy value (empty ones included).
func decideProfileTimezones(def string, zones []string) profileTZDecision {
	distinct := map[string]bool{}
	for _, z := range zones {
		if z != "" {
			distinct[z] = true
		}
	}
	var only string
	for z := range distinct {
		only = z
	}

	switch {
	case def == "" && len(distinct) == 1 && validateDefaultTimezone(only) == nil:
		return profileTZDecision{copyZone: only, action: func(v string) string {
			if v == "" {
				return "empty value removed"
			}
			return "copied into agent_defaults.default_timezone"
		}}
	case def == "" && len(distinct) == 1:
		return profileTZDecision{action: func(v string) string {
			if v == "" {
				return "empty value removed"
			}
			return "dropped: not a valid IANA time zone name, so it was not copied into agent_defaults.default_timezone; agents on this profile move to UTC"
		}}
	case def == "" && len(distinct) > 1:
		return profileTZDecision{action: func(v string) string {
			if v == "" {
				return "empty value removed"
			}
			return "dropped: profiles set different zones and agent_defaults.default_timezone is empty, so nothing was copied; agents on this profile move to UTC (use broker- or project-scope TZ environment variables instead)"
		}}
	default:
		return profileTZDecision{action: func(v string) string {
			switch v {
			case "":
				return "empty value removed"
			case def:
				return "matches agent_defaults.default_timezone; nothing to copy"
			default:
				return fmt.Sprintf("dropped: agent_defaults.default_timezone %q is kept; agents on this profile move to it", def)
			}
		}}
	}
}

// RetireProfileTimezones is the one-time step that retires stored
// runtime-profile timezone values. The hub runs it at every start, after
// operational settings are loaded and seeded and before the agent
// dispatcher is wired; once the values are gone it finds nothing to do.
//
// DB tier (DBTier == true, Postgres): the five-case table decides whether the
// single unambiguous zone is copied into agent_defaults.default_timezone as
// admin-managed, then every profiles.<name>.timezone key is stripped from the
// hub_settings profiles row. Writes go through OperationalSettings.Update with
// each section's current revision and updatedBy profileTimezoneRetireUpdatedBy.
// agent_defaults is written before profiles, so a crash between the two
// writes reruns as "zone equals default": the rerun only strips.
//
// SQLite with operational settings (DBTier == false, ops != nil): strips every
// profiles.<name>.timezone key from the hub_settings profiles row and, in the
// copy case while agent_defaults is not already admin-managed, writes
// default_timezone into settings.yaml with the comment-preserving editor
// (config.PrepareSettingsPathEdits) and updates the seeded agent_defaults row
// with updatedBy "seed" so settings.yaml keeps owning agent_defaults.
//
// File-only mode (ops == nil): settings.yaml is not rewritten. The step logs
// each value, and the line to add when the table would have copied it.
func RetireProfileTimezones(ctx context.Context, ops *OperationalSettings, in ProfileTimezoneRetireInput, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	if ops == nil {
		logFileTierProfileTimezones(in.File, log)
		return nil
	}
	var err error
	for attempt := 0; attempt < profileTimezoneRetireAttempts; attempt++ {
		err = retireProfileTimezones(ctx, ops, in, log)
		if !errors.Is(err, store.ErrRevisionConflict) {
			return err
		}
		log.Info("profile timezone retirement: settings changed concurrently; rereading", "attempt", attempt+1)
	}
	return err
}

// logFileTierProfileTimezones logs one warning per profiles.<name>.timezone
// key in the settings file. The value has no effect.
func logFileTierProfileTimezones(scan config.SettingsFileProfileTimezoneScan, log *slog.Logger) {
	if len(scan.ProfileTimezones) == 0 {
		return
	}
	zones := make([]string, 0, len(scan.ProfileTimezones))
	for _, f := range scan.ProfileTimezones {
		zones = append(zones, f.Timezone)
	}
	decision := decideProfileTimezones(scan.DefaultTimezone, zones)
	for _, f := range scan.ProfileTimezones {
		action := decision.action(f.Timezone)
		if f.Timezone == "" {
			action = "empty value ignored; remove the key from the file"
		} else if decision.copyZone != "" {
			action = fmt.Sprintf("ignored; to keep it, add the top-level line `default_timezone: %s` to %s "+
				"(the settings file form of agent_defaults.default_timezone) before saving server config from the admin UI, "+
				"because that save rewrites the profiles section without this key", decision.copyZone, scan.Path)
		}
		log.Warn("runtime-profile timezone was removed and has no effect; settings file not modified",
			"file", scan.Path, "profile", f.Profile, "timezone", f.Timezone, "action", action)
	}
}

// hubSettingDoc reads a hub_settings row as a raw JSON object. A missing row
// returns (nil, nil).
func hubSettingDoc(ctx context.Context, st store.HubSettingStore, section string) (*store.HubSetting, map[string]any, error) {
	row, err := st.GetHubSetting(ctx, section)
	if errors.Is(err, store.ErrNotFound) {
		return nil, map[string]any{}, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading %s settings: %w", section, err)
	}
	doc := map[string]any{}
	if len(row.Value) > 0 {
		if err := json.Unmarshal(row.Value, &doc); err != nil {
			return nil, nil, fmt.Errorf("parsing %s settings: %w", section, err)
		}
	}
	return row, doc, nil
}

// writeDefaultTimezoneToSettingsFile writes top-level default_timezone into
// settings.yaml in dir using the comment-preserving in-place editor under
// config.LockSettingsDir. Lock order: acquired and released before any DB
// write or s.mu acquisition.
func writeDefaultTimezoneToSettingsFile(dir, zone string) (string, bool, error) {
	lock, err := config.LockSettingsDir(dir)
	if err != nil {
		return "", false, fmt.Errorf("locking settings directory %s: %w", dir, err)
	}
	defer lock.Unlock()

	staged, err := config.PrepareSettingsPathEdits(dir, []config.SettingsPathEdit{
		{Path: []string{"default_timezone"}, Value: zone},
	})
	if err != nil {
		return "", false, fmt.Errorf("preparing default_timezone edit in %s: %w", dir, err)
	}
	if err := staged.Commit(lock); err != nil {
		return "", false, fmt.Errorf("writing default_timezone to %s: %w", dir, err)
	}
	settingsPath := config.GetSettingsPath(dir)
	if settingsPath == "" {
		settingsPath = filepath.Join(dir, "settings.yaml")
	}
	return settingsPath, len(staged.Changed) > 0, nil
}

func retireProfileTimezones(ctx context.Context, ops *OperationalSettings, in ProfileTimezoneRetireInput, log *slog.Logger) error {
	file := in.File
	profRow, profDoc, err := hubSettingDoc(ctx, ops.store, "profiles")
	if err != nil {
		return err
	}
	rowValues := config.LegacyProfileTimezonesFromProfiles(profDoc)

	// Values only in the settings file count while the profiles row is
	// seeded from that file: the seed extraction strips them, so the file
	// is the only place they still exist.
	var fileValues []config.LegacyProfileTimezone
	if profRow == nil || profRow.Origin == "seeded" {
		fileValues = file.ProfileTimezones
	}
	if len(rowValues) == 0 && len(fileValues) == 0 {
		return nil
	}

	adRow, adDoc, err := hubSettingDoc(ctx, ops.store, "agent_defaults")
	if err != nil {
		return err
	}
	def, _ := adDoc["default_timezone"].(string)
	if !in.DBTier && def == "" && (adRow == nil || adRow.Origin != "managed") && file.DefaultTimezone != "" {
		def = file.DefaultTimezone
	}

	zones := make([]string, 0, len(rowValues)+len(fileValues))
	for _, v := range rowValues {
		zones = append(zones, v.Timezone)
	}
	for _, v := range fileValues {
		zones = append(zones, v.Timezone)
	}
	decision := decideProfileTimezones(def, zones)

	// 1. agent_defaults first (copy case only).
	// On Postgres (DBTier), or when agent_defaults is already admin-managed,
	// write agent_defaults as "managed" in hub_settings.
	// On SQLite while settings.yaml owns agent_defaults, write default_timezone
	// into settings.yaml with the comment-preserving editor and update the
	// seeded agent_defaults row with updatedBy "seed" so settings.yaml keeps
	// owning agent_defaults (including across BackfillOrigin on subsequent boots).
	if decision.copyZone != "" {
		adDoc["default_timezone"] = decision.copyZone
		doc, err := json.Marshal(adDoc)
		if err != nil {
			return fmt.Errorf("encoding agent_defaults: %w", err)
		}
		// The write is validated against the section schema, so a stored
		// value that no longer passes it (a legacy default_thinking_level
		// of 0) would fail the copy. Drop such values with a warning that
		// names their path, as a server-config save does
		// (mergeSectionOnCurrent; ptone/scion#3898).
		doc, err = dropInvalidStoredAgentDefaults(doc, log)
		if err != nil {
			return err
		}
		var rev int64 // 0 = create-only when there is no row yet
		if adRow != nil {
			rev = adRow.Revision
		}
		if !in.DBTier && (adRow == nil || adRow.Origin != "managed") {
			settingsDir := in.SettingsDir
			if settingsDir == "" && file.Path != "" {
				settingsDir = filepath.Dir(file.Path)
			}
			if settingsDir == "" {
				return fmt.Errorf("writing default_timezone to settings file: settings directory not set")
			}
			settingsPath, changed, err := writeDefaultTimezoneToSettingsFile(settingsDir, decision.copyZone)
			if err != nil {
				return err
			}
			if _, err := ops.Update(ctx, "agent_defaults", doc, "seed", rev, "seeded"); err != nil {
				return fmt.Errorf("updating seeded agent_defaults.default_timezone: %w", err)
			}
			if changed {
				log.Warn("runtime-profile timezone copied into settings.yaml default_timezone (agent_defaults.default_timezone); "+
					"it now applies to every agent with no pinned timezone and no TZ environment variable. "+
					"Remove default_timezone from the file to undo",
					"file", settingsPath, "default_timezone", decision.copyZone)
			}
		} else {
			if _, err := ops.Update(ctx, "agent_defaults", doc, profileTimezoneRetireUpdatedBy, rev, "managed"); err != nil {
				return fmt.Errorf("writing agent_defaults.default_timezone: %w", err)
			}
			log.Warn("runtime-profile timezone copied into agent_defaults.default_timezone; it now applies to every agent "+
				"with no pinned timezone and no TZ environment variable. Clear Default timezone in admin server config to undo. "+
				"agent_defaults is now admin-managed: settings.yaml no longer seeds it on this hub",
				"default_timezone", decision.copyZone)
		}
	}

	// 2. Then strip the profiles row, keeping its origin. This write is
	// outside the image_registry persistence rule (ptone/scion#3916): it
	// keeps the origin and only deletes timezone keys. If a seeded row
	// reaches this step, write updated_by "seed" so the next boot's
	// BackfillOrigin does not adopt the row as managed.
	if len(rowValues) > 0 {
		for _, v := range rowValues {
			if p, ok := profDoc[v.Profile].(map[string]any); ok {
				delete(p, config.LegacyProfileTimezoneKey)
			}
		}
		// The write is validated against the profiles section schema, which
		// refuses a profile key with no V1ProfileConfig field. Drop such
		// stored keys (for example a retired env) so they do not block the
		// strip, as a server-config save drops forbidden stored keys
		// (dropKeysForbiddenBySchema).
		if err := dropForbiddenStoredProfileKeys(profDoc, log); err != nil {
			return err
		}
		doc, err := json.Marshal(profDoc)
		if err != nil {
			return fmt.Errorf("encoding profiles: %w", err)
		}
		profUpdatedBy := profileTimezoneRetireUpdatedBy
		if profRow.Origin == "seeded" {
			profUpdatedBy = "seed"
		}
		if _, err := ops.Update(ctx, "profiles", doc, profUpdatedBy, profRow.Revision, profRow.Origin); err != nil {
			return fmt.Errorf("stripping profiles.*.timezone: %w", err)
		}
		for _, v := range rowValues {
			log.Warn("runtime-profile timezone was removed; stripped from the hub profiles settings",
				"profile", v.Profile, "timezone", v.Timezone, "action", decision.action(v.Timezone))
		}
	}

	for _, v := range fileValues {
		log.Warn("runtime-profile timezone in the settings file is ignored by this hub; remove it from the file",
			"file", file.Path, "profile", v.Profile, "timezone", v.Timezone, "action", decision.action(v.Timezone))
	}
	return nil
}

// dropForbiddenStoredProfileKeys removes from each profile object in
// profDoc the keys the profiles section schema does not allow (the
// per-profile schema's properties, with additionalProperties false),
// applying dropKeysForbiddenBySchema to each profile. It logs the dropped
// key paths, never their values.
func dropForbiddenStoredProfileKeys(profDoc map[string]any, log *slog.Logger) error {
	sec, _ := opsettings.SchemaInfo()["profiles"].Schema.(map[string]interface{})
	entry, _ := sec["additionalProperties"].(map[string]interface{})
	if entry == nil {
		return nil
	}
	names := make([]string, 0, len(profDoc))
	for name := range profDoc {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p, ok := profDoc[name].(map[string]any)
		if !ok {
			continue
		}
		raw := make(map[string]json.RawMessage, len(p))
		for k, v := range p {
			b, err := json.Marshal(v)
			if err != nil {
				return fmt.Errorf("encoding profiles.%s.%s: %w", name, k, err)
			}
			raw[k] = b
		}
		dropped := dropKeysForbiddenBySchema("profiles."+name, entry, raw)
		if len(dropped) == 0 {
			continue
		}
		for k := range p {
			if _, kept := raw[k]; !kept {
				delete(p, k)
			}
		}
		log.Warn("removing stored profile keys the profiles section schema does not allow", "keys", dropped)
	}
	return nil
}

// dropInvalidStoredAgentDefaults removes from an agent_defaults document the
// keys other than default_timezone whose value fails the section schema
// (dropInvalidCarriedKeys), logging their paths but not their values.
func dropInvalidStoredAgentDefaults(doc json.RawMessage, log *slog.Logger) (json.RawMessage, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(doc, &raw); err != nil {
		return nil, fmt.Errorf("decoding agent_defaults: %w", err)
	}
	schema, _ := opsettings.SchemaInfo()["agent_defaults"].Schema.(map[string]interface{})
	validate := func(d json.RawMessage) bool { return len(opsettings.Validate("agent_defaults", d)) == 0 }
	dropped := dropInvalidCarriedKeys("agent_defaults", schema, raw, map[string]bool{"default_timezone": true}, validate)
	if len(dropped) == 0 {
		return doc, nil
	}
	log.Warn("removing stored agent_defaults keys whose value fails the section schema before copying the profile timezone",
		"section", "agent_defaults", "keys", dropped)
	out, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("encoding agent_defaults: %w", err)
	}
	return out, nil
}
