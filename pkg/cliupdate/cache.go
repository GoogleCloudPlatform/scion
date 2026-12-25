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

package cliupdate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/util/filelock"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
)

const (
	checkCacheFileName = "check-cache.json"
	checkCacheLockName = "check-cache.lock"
)

// CheckCache is persisted at ~/.scion/update/check-cache.json via privatefs +
// filelock. It tracks passive update checks, version skew throttling,
// one-time Hub CLI hosting hints, and failed auto-apply tag suppression.
type CheckCache struct {
	CheckedAt           time.Time `json:"checked_at,omitempty"`
	Source              string    `json:"source,omitempty"`
	LatestVersion       string    `json:"latest_version,omitempty"`
	Channel             string    `json:"channel,omitempty"`
	HubVersion          string    `json:"hub_version,omitempty"`
	SuppressedTag       string    `json:"suppressed_tag,omitempty"`
	LastError           string    `json:"last_error,omitempty"`
	LastSkewWarnAt      time.Time `json:"last_skew_warn_at,omitempty"`
	HubHostingHintShown bool      `json:"hub_hosting_hint_shown,omitempty"`
}

// ReadCheckCache reads ~/.scion/update/check-cache.json without creating the
// directory. Missing or unreadable cache files return an empty CheckCache.
func ReadCheckCache(updateDir string) (*CheckCache, error) {
	if updateDir == "" {
		return &CheckCache{}, nil
	}
	tree, err := privatefs.OpenTree(updateDir, privatefs.TreeOptions{CreateAnchor: false})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &CheckCache{}, nil
		}
		return &CheckCache{}, err
	}
	defer func() { _ = tree.Close() }()

	data, err := tree.ReadPrivate(checkCacheFileName, 1<<20)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &CheckCache{}, nil
		}
		return &CheckCache{}, err
	}
	var cache CheckCache
	if err := json.Unmarshal(data, &cache); err != nil {
		return &CheckCache{}, nil
	}
	return &cache, nil
}

// UpdateCheckCache atomically loads, mutates, and writes check-cache.json
// under an exclusive filelock inside a privatefs tree.
func UpdateCheckCache(updateDir string, mutate func(*CheckCache)) (*CheckCache, error) {
	if updateDir == "" {
		return nil, fmt.Errorf("update directory is required")
	}
	tree, err := privatefs.OpenTree(updateDir, privatefs.TreeOptions{CreateAnchor: true})
	if err != nil {
		return nil, fmt.Errorf("open update dir for check-cache: %w", err)
	}
	defer func() { _ = tree.Close() }()

	lockPath := filepath.Join(tree.Anchor(), checkCacheLockName)
	lock, err := filelock.Acquire(lockPath, 0o600, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("acquire check-cache lock: %w", err)
	}
	defer lock.Unlock()

	var cache CheckCache
	if data, err := tree.ReadPrivate(checkCacheFileName, 1<<20); err == nil {
		_ = json.Unmarshal(data, &cache)
	}

	if mutate != nil {
		mutate(&cache)
	}

	out, err := json.MarshalIndent(&cache, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal check-cache: %w", err)
	}
	out = append(out, '\n')
	if err := tree.WriteFile(checkCacheFileName, out, privatefs.Private); err != nil {
		return nil, fmt.Errorf("write check-cache.json: %w", err)
	}
	return &cache, nil
}

// RecordCheckResult persists the outcome of a check (or failed check) into
// check-cache.json. The attempted source is always persisted even on error;
// when an error occurs after switching sources, stale LatestVersion and
// Channel values from the previous source are cleared so they are never
// displayed or auto-applied.
func RecordCheckResult(updateDir, source string, res *Result, checkErr error, now time.Time) (*CheckCache, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	attemptedSource := strings.TrimSpace(source)
	if attemptedSource == "" && res != nil {
		attemptedSource = strings.TrimSpace(res.Source)
	}
	return UpdateCheckCache(updateDir, func(c *CheckCache) {
		c.CheckedAt = now.UTC()
		if checkErr != nil {
			if attemptedSource != "" {
				if c.Source != attemptedSource {
					c.LatestVersion = ""
					c.Channel = ""
				}
				c.Source = attemptedSource
			}
			c.LastError = StripControlChars(RedactURLInText(checkErr.Error()))
			return
		}
		if res != nil {
			c.Source = res.Source
			c.Channel = res.Channel
			c.LatestVersion = SanitizeVersionForDisplay(res.TargetVersion)
			c.LastError = ""
		} else if attemptedSource != "" {
			c.Source = attemptedSource
			c.LastError = ""
		}
	})
}

// RecordAutoApplyFailure records targetTag in suppressed_tag and records the
// sanitized error in last_error so background auto_apply does not retry a
// broken release in a loop.
func RecordAutoApplyFailure(updateDir, targetTag string, applyErr error) (*CheckCache, error) {
	return UpdateCheckCache(updateDir, func(c *CheckCache) {
		if targetTag != "" {
			c.SuppressedTag = SanitizeVersionForDisplay(targetTag)
		}
		if applyErr != nil {
			c.LastError = StripControlChars(RedactURLInText(applyErr.Error()))
		}
	})
}

// IsCacheFresh reports whether cache has a CheckedAt timestamp within
// intervalHours of now.
func IsCacheFresh(cache *CheckCache, intervalHours int, now time.Time) bool {
	if cache == nil || cache.CheckedAt.IsZero() {
		return false
	}
	if intervalHours < 1 {
		intervalHours = DefaultCheckIntervalHours
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	age := now.Sub(cache.CheckedAt)
	return age >= 0 && age < time.Duration(intervalHours)*time.Hour
}

// ShouldAutoApply reports whether background auto_apply should run for the
// cached latest version. It returns false if auto_apply is disabled, pinned at
// the current version, package-manager-managed, a downgrade, ClassUnknown, or
// suppressed in check-cache.json.
func ShouldAutoApply(cfg *EffectiveConfig, cache *CheckCache, currentVersion, targetPath, goos string) (string, bool) {
	if cfg == nil || !cfg.AutoApply || cache == nil {
		return "", false
	}
	latest := strings.TrimSpace(cache.LatestVersion)
	if latest == "" || !update.IsReleaseTag(latest) {
		return "", false
	}
	if cache.SuppressedTag != "" && cache.SuppressedTag == latest {
		return "", false
	}
	// Skip if pinned at current version (or if cached latest doesn't match pin).
	if cfg.Pin != "" {
		if cfg.Pin == currentVersion || latest != cfg.Pin {
			return "", false
		}
	}
	if goos == "" {
		goos = runtime.GOOS
	}
	if targetPath != "" && DetectPackageManager(targetPath, goos) != nil {
		return "", false
	}
	cls := update.Compare(currentVersion, latest)
	if cls != update.ClassUpgrade && cls != update.ClassSwitchNewer {
		return "", false
	}
	return latest, true
}

// PassiveCheckOptions configures EvaluatePassiveCheck.
type PassiveCheckOptions struct {
	CurrentVersion string
	Config         *EffectiveConfig
	UpdateDir      string
	TargetPath     string
	GOOS           string
	Interactive    bool
	IsJSON         bool
	IsAgentMode    bool
	Now            time.Time
}

// PassiveCheckDecision is the action recommended by EvaluatePassiveCheck.
type PassiveCheckDecision struct {
	Notice         string // sanitized one-line stderr notice (empty if none)
	SpawnRefresh   bool   // true when cache is stale and a detached refresh should start
	SpawnAutoApply bool   // true when opt-in auto_apply should start in background
	AutoApplyTag   string // target tag for background auto_apply
}

// EvaluatePassiveCheck inspects check-cache.json and returns any stderr notice
// and/or background actions for an interactive human-mode TTY command.
func EvaluatePassiveCheck(opts PassiveCheckOptions) PassiveCheckDecision {
	if !opts.Interactive || opts.IsJSON || opts.IsAgentMode || opts.Config == nil || !opts.Config.AutoCheck {
		return PassiveCheckDecision{}
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	cache, err := ReadCheckCache(opts.UpdateDir)
	if err != nil {
		return PassiveCheckDecision{SpawnRefresh: true}
	}

	// If the user switched sources since the cache was written, treat as stale.
	sourceMismatch := cache.Source != "" && cache.Source != opts.Config.Source
	if sourceMismatch || !IsCacheFresh(cache, opts.Config.CheckIntervalHours, now) {
		return PassiveCheckDecision{SpawnRefresh: true}
	}

	var dec PassiveCheckDecision
	latest := strings.TrimSpace(cache.LatestVersion)
	if latest != "" && update.IsReleaseTag(latest) {
		cls := update.Compare(opts.CurrentVersion, latest)
		if cls == update.ClassUpgrade || cls == update.ClassSwitchNewer {
			src := cache.Source
			if src == "" {
				src = opts.Config.Source
			}
			cur := SanitizeVersionForDisplay(opts.CurrentVersion)
			if cur == "" {
				cur = "unknown"
			}
			dec.Notice = fmt.Sprintf(
				"Update available: %s (current: %s, source: %s). Run 'scion update' to upgrade.",
				SanitizeVersionForDisplay(latest),
				cur,
				StripControlChars(src),
			)
			if tag, ok := ShouldAutoApply(opts.Config, cache, opts.CurrentVersion, opts.TargetPath, opts.GOOS); ok {
				dec.SpawnAutoApply = true
				dec.AutoApplyTag = tag
			}
		}
	}
	return dec
}
