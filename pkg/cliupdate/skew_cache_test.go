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
	"bytes"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClassifySkew(t *testing.T) {
	assert.Equal(t, SkewNone, ClassifySkew("v0.12.0", "v0.12.0"))
	assert.Equal(t, SkewNone, ClassifySkew("dev", "v0.12.0"))
	assert.Equal(t, SkewNone, ClassifySkew("v0.12.0", "dev"))
	assert.Equal(t, SkewNone, ClassifySkew("unknown", "v0.12.0"))
	assert.Equal(t, SkewNone, ClassifySkew("", "v0.12.0"))

	assert.Equal(t, SkewMinorOrPatch, ClassifySkew("v0.12.0", "v0.12.1"))
	assert.Equal(t, SkewMinorOrPatch, ClassifySkew("v0.12.0", "v0.13.0"))
	assert.Equal(t, SkewMinorOrPatch, ClassifySkew("nightly-20261220", "nightly-20261225"))
	assert.Equal(t, SkewMajor, ClassifySkew("v1.2.0", "v2.0.0"))
	assert.Equal(t, SkewMajor, ClassifySkew("v0.12.0", "v1.0.0"))
}

func TestHandleSkewHeaders_ANSIStrippedAndThrottled(t *testing.T) {
	updateDir := filepath.Join(t.TempDir(), "update")
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	// 1. ANSI escape sequences in X-Scion-Hub-Version must be stripped before stderr.
	var buf bytes.Buffer
	HandleSkewHeaders(SkewOptions{
		CLIVersion:       "v0.12.0",
		HubVersionHeader: "\x1b[31mv0.12.9\x1b[0m\x1b]0;pwned\x07",
		CLIHostingHeader: "enabled",
		EffectiveSource:  SourceGitHub,
		UpdateDir:        updateDir,
		Interactive:      true,
		Stderr:           &buf,
		Now:              t0,
	})
	out := buf.String()
	assert.NotContains(t, out, "\x1b", "ANSI escape sequences must be stripped")
	assert.NotContains(t, out, "\x07", "BEL control char must be stripped")
	assert.Contains(t, out, "v0.12.0")
	assert.Contains(t, out, "v0.12.9")
	assert.Contains(t, out, HubHostingHintText)

	// 2. Second call within 24h must throttle BOTH the minor/patch skew warning
	// and the one-time Hub hosting hint.
	buf.Reset()
	HandleSkewHeaders(SkewOptions{
		CLIVersion:       "v0.12.0",
		HubVersionHeader: "v0.12.9",
		CLIHostingHeader: "enabled",
		EffectiveSource:  SourceGitHub,
		UpdateDir:        updateDir,
		Interactive:      true,
		Stderr:           &buf,
		Now:              t0.Add(2 * time.Hour),
	})
	assert.Empty(t, buf.String(), "minor skew and one-time hosting hint should be throttled within 24h")

	// 3. After 24h, minor skew warns again, but the one-time hosting hint stays suppressed.
	buf.Reset()
	HandleSkewHeaders(SkewOptions{
		CLIVersion:       "v0.12.0",
		HubVersionHeader: "v0.12.9",
		CLIHostingHeader: "enabled",
		EffectiveSource:  SourceGitHub,
		UpdateDir:        updateDir,
		Interactive:      true,
		Stderr:           &buf,
		Now:              t0.Add(25 * time.Hour),
	})
	assert.Contains(t, buf.String(), "v0.12.9")
	assert.NotContains(t, buf.String(), HubHostingHintText, "one-time hosting hint must not repeat")

	// 4. Major skew warns on EVERY interactive command (not throttled).
	for i := 0; i < 2; i++ {
		buf.Reset()
		HandleSkewHeaders(SkewOptions{
			CLIVersion:       "v1.0.0",
			HubVersionHeader: "v2.0.0",
			EffectiveSource:  SourceHub,
			UpdateDir:        updateDir,
			Interactive:      true,
			Stderr:           &buf,
			Now:              t0.Add(26*time.Hour + time.Duration(i)*time.Minute),
		})
		assert.Contains(t, buf.String(), "WARNING: Major version mismatch")
		assert.Contains(t, buf.String(), "v2.0.0")
	}

	// 5. JSON mode and agent mode suppress all skew output.
	buf.Reset()
	HandleSkewHeaders(SkewOptions{
		CLIVersion:       "v1.0.0",
		HubVersionHeader: "v2.0.0",
		CLIHostingHeader: "enabled",
		EffectiveSource:  SourceGitHub,
		UpdateDir:        updateDir,
		Interactive:      true,
		IsJSON:           true,
		Stderr:           &buf,
		Now:              t0.Add(48 * time.Hour),
	})
	assert.Empty(t, buf.String())

	buf.Reset()
	HandleSkewHeaders(SkewOptions{
		CLIVersion:       "v1.0.0",
		HubVersionHeader: "v2.0.0",
		CLIHostingHeader: "enabled",
		EffectiveSource:  SourceGitHub,
		UpdateDir:        updateDir,
		Interactive:      true,
		IsAgentMode:      true,
		Stderr:           &buf,
		Now:              t0.Add(48 * time.Hour),
	})
	assert.Empty(t, buf.String())
}

func TestPassiveCheckCacheAndAutoApplySuppression(t *testing.T) {
	updateDir := filepath.Join(t.TempDir(), "update")
	t0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	cfg := &EffectiveConfig{
		Source:             SourceHub,
		Channel:            "stable",
		AutoCheck:          true,
		AutoApply:          true,
		CheckIntervalHours: 24,
	}

	// Missing cache -> stale, spawn refresh, no notice.
	dec := EvaluatePassiveCheck(PassiveCheckOptions{
		CurrentVersion: "v0.12.0",
		Config:         cfg,
		UpdateDir:      updateDir,
		TargetPath:     "/usr/local/bin/scion",
		GOOS:           "linux",
		Interactive:    true,
		Now:            t0,
	})
	assert.True(t, dec.SpawnRefresh)
	assert.False(t, dec.SpawnAutoApply)
	assert.Empty(t, dec.Notice)

	// Record fresh check result -> prints notice and enables auto_apply.
	_, err := RecordCheckResult(updateDir, SourceHub, &Result{
		Source:        SourceHub,
		Channel:       "stable",
		TargetVersion: "v0.12.1",
	}, nil, t0)
	require.NoError(t, err)

	dec = EvaluatePassiveCheck(PassiveCheckOptions{
		CurrentVersion: "v0.12.0",
		Config:         cfg,
		UpdateDir:      updateDir,
		TargetPath:     "/usr/local/bin/scion",
		GOOS:           "linux",
		Interactive:    true,
		Now:            t0.Add(1 * time.Hour),
	})
	assert.False(t, dec.SpawnRefresh)
	assert.Contains(t, dec.Notice, "Update available: v0.12.1")
	assert.True(t, dec.SpawnAutoApply)
	assert.Equal(t, "v0.12.1", dec.AutoApplyTag)

	// Package-manager-managed binary must NOT auto_apply.
	decPM := EvaluatePassiveCheck(PassiveCheckOptions{
		CurrentVersion: "v0.12.0",
		Config:         cfg,
		UpdateDir:      updateDir,
		TargetPath:     "/opt/homebrew/Cellar/scion/0.12.0/bin/scion",
		GOOS:           "darwin",
		Interactive:    true,
		Now:            t0.Add(1 * time.Hour),
	})
	assert.NotEmpty(t, decPM.Notice)
	assert.False(t, decPM.SpawnAutoApply)

	// Record auto_apply failure for v0.12.1 -> suppressed_tag prevents retry loop.
	cache, err := RecordAutoApplyFailure(updateDir, "v0.12.1", errors.New("checksum mismatch"))
	require.NoError(t, err)
	assert.Equal(t, "v0.12.1", cache.SuppressedTag)

	decSuppressed := EvaluatePassiveCheck(PassiveCheckOptions{
		CurrentVersion: "v0.12.0",
		Config:         cfg,
		UpdateDir:      updateDir,
		TargetPath:     "/usr/local/bin/scion",
		GOOS:           "linux",
		Interactive:    true,
		Now:            t0.Add(2 * time.Hour),
	})
	assert.NotEmpty(t, decSuppressed.Notice)
	assert.False(t, decSuppressed.SpawnAutoApply, "suppressed_tag must prevent auto_apply retry loop")

	// Downgrade and ClassUnknown must never auto_apply.
	_, ok := ShouldAutoApply(cfg, &CheckCache{LatestVersion: "v0.11.0"}, "v0.12.0", "/usr/local/bin/scion", "linux")
	assert.False(t, ok, "downgrade must not auto_apply")
	_, ok = ShouldAutoApply(cfg, &CheckCache{LatestVersion: "v0.12.1"}, "dev", "/usr/local/bin/scion", "linux")
	assert.False(t, ok, "ClassUnknown (dev) must not auto_apply")

	// Pinned at current version must not auto_apply.
	pinnedCfg := *cfg
	pinnedCfg.Pin = "v0.12.0"
	_, ok = ShouldAutoApply(&pinnedCfg, &CheckCache{LatestVersion: "v0.12.1"}, "v0.12.0", "/usr/local/bin/scion", "linux")
	assert.False(t, ok, "pinned at current version must not auto_apply")
}

func TestPassiveCheck_SourceSwitchErrorPersistsSourceAndClearsStaleVersion(t *testing.T) {
	updateDir := filepath.Join(t.TempDir(), "update")
	t0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	// 1. Seed cache with a successful github check showing an upgrade.
	_, err := RecordCheckResult(updateDir, SourceGitHub, &Result{
		Source:        SourceGitHub,
		Channel:       "stable",
		TargetVersion: "v0.12.5",
	}, nil, t0)
	require.NoError(t, err)

	// 2. Switch to hub and record a failed check.
	cache, err := RecordCheckResult(updateDir, SourceHub, nil, errors.New("hub unreachable"), t0.Add(10*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, SourceHub, cache.Source)
	assert.Empty(t, cache.LatestVersion, "stale version from previous source must be cleared")
	assert.Empty(t, cache.Channel, "stale channel from previous source must be cleared")
	assert.Contains(t, cache.LastError, "hub unreachable")

	// 3. Subsequent interactive check within check_interval_hours must honor TTL
	// (no refresh storm) and must not display or auto-apply the stale github version.
	dec := EvaluatePassiveCheck(PassiveCheckOptions{
		CurrentVersion: "v0.12.0",
		Config: &EffectiveConfig{
			Source:             SourceHub,
			Channel:            "stable",
			AutoCheck:          true,
			AutoApply:          true,
			CheckIntervalHours: 24,
		},
		UpdateDir:   updateDir,
		TargetPath:  "/usr/local/bin/scion",
		GOOS:        "linux",
		Interactive: true,
		Now:         t0.Add(1 * time.Hour),
	})
	assert.False(t, dec.SpawnRefresh, "failed check for new source must respect check_interval_hours")
	assert.Empty(t, dec.Notice, "stale version from previous source must not be shown")
	assert.False(t, dec.SpawnAutoApply)
}
