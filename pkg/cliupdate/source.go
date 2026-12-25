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

// Package cliupdate implements CLI auto-update resolution, verification,
// cross-platform atomic binary replacement, and rollback.
package cliupdate

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
)

const (
	// SourceGitHub resolves releases from GitHub (LATEST.json + GitHub Releases).
	SourceGitHub = "github"
	// SourceHub resolves releases from a Scion Hub (implemented in Phase 3).
	SourceHub = "hub"
	// SourceCustomURL resolves releases from a custom HTTPS/GCS URL (deferred).
	SourceCustomURL = "custom_url"

	// DefaultGitHubRepo is the default GitHub repository for CLI releases.
	DefaultGitHubRepo = "GoogleCloudPlatform/scion"

	// DefaultCheckIntervalHours is the default passive update check TTL.
	DefaultCheckIntervalHours = 24

	// MaxChecksumsSize caps SHA256SUMS downloads at 1 MiB.
	MaxChecksumsSize int64 = 1 << 20

	// MaxArchiveSize caps both compressed archive downloads and uncompressed
	// extracted binary output at 256 MiB.
	MaxArchiveSize int64 = 256 << 20

	// MaxReleaseRedirects caps HTTP redirect hops on GitHub release downloads.
	MaxReleaseRedirects = 5

	// SelfCheckTimeout bounds pre-swap and post-swap `<binary> version --format json`.
	SelfCheckTimeout = 5 * time.Second

	// RetainedBackups is the number of previous CLI binaries kept for rollback.
	RetainedBackups = 1
)

// ResolveRequest specifies what release an UpdateSource should resolve.
type ResolveRequest struct {
	CurrentVersion string
	Channel        string
	Pin            string
	Version        string // explicit --version override (takes precedence over Pin)
	GOOS           string
	GOARCH         string
}

// ResolvedRelease describes a single resolved CLI release and its platform asset.
type ResolvedRelease struct {
	Source       string // "github" | "hub" | "custom_url"
	Origin       string // e.g. "github", "github_mirror", "admin_upload", "custom_url"
	Tag          string // validated by update.IsReleaseTag
	Channel      string // "stable" | "preview" | "nightly" | ""
	PublishedAt  time.Time
	AssetName    string // e.g. "scion-darwin-arm64.tar.gz" or "scion-windows-amd64.zip"
	AssetURL     string
	ChecksumsURL string
	ReleaseURL   string
	ExpectedSHA  string // optional manifest-declared sha256 (cross-checked against SHA256SUMS)
	SignatureURL string // optional future Sigstore bundle URL
}

// UpdateSource resolves and streams CLI release artifacts from a configured source.
type UpdateSource interface {
	Name() string
	Resolve(ctx context.Context, req ResolveRequest) (*ResolvedRelease, error)
	OpenChecksums(ctx context.Context, rel *ResolvedRelease) (io.ReadCloser, error)
	OpenAsset(ctx context.Context, rel *ResolvedRelease) (io.ReadCloser, int64, error)
}

// FlagOverrides captures explicit CLI flags that outrank env vars and global config.
type FlagOverrides struct {
	Source    string
	Channel   string
	Version   string
	CustomURL string
}

// EffectiveConfig is the merged, validated CLI update configuration after
// applying precedence: CLI flags > env vars > global ~/.scion/settings.yaml > defaults.
type EffectiveConfig struct {
	Source             string
	Channel            string
	Pin                string
	Version            string // one-shot --version override
	AutoCheck          bool
	AutoApply          bool
	CheckIntervalHours int
	GitHubRepo         string
	Hub                string
	CustomURL          string
}

// ResolveConfig computes EffectiveConfig using strict precedence:
// CLI flags > env vars (SCION_CLI_UPDATE_*) > global settings > built-in defaults.
func ResolveConfig(currentVersion string, flags FlagOverrides, getenv func(string) string, globalCfg *config.V1CLIUpdateConfig) (*EffectiveConfig, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if globalCfg == nil {
		globalCfg = &config.V1CLIUpdateConfig{}
	}

	cfg := &EffectiveConfig{
		Source:             SourceGitHub,
		Channel:            update.DetectChannel(currentVersion),
		AutoCheck:          true,
		AutoApply:          false,
		CheckIntervalHours: DefaultCheckIntervalHours,
		GitHubRepo:         DefaultGitHubRepo,
	}
	if cfg.Channel == "" {
		cfg.Channel = "stable"
	}

	// Layer 3: global ~/.scion/settings.yaml
	if globalCfg.Source != "" {
		cfg.Source = strings.TrimSpace(globalCfg.Source)
	}
	if globalCfg.Channel != "" {
		cfg.Channel = strings.TrimSpace(globalCfg.Channel)
	}
	if globalCfg.Pin != "" {
		cfg.Pin = strings.TrimSpace(globalCfg.Pin)
	}
	if globalCfg.AutoCheck != nil {
		cfg.AutoCheck = *globalCfg.AutoCheck
	}
	if globalCfg.AutoApply != nil {
		cfg.AutoApply = *globalCfg.AutoApply
	}
	if globalCfg.CheckIntervalHours != nil && *globalCfg.CheckIntervalHours >= 1 {
		cfg.CheckIntervalHours = *globalCfg.CheckIntervalHours
	}
	if globalCfg.GitHubRepo != "" {
		cfg.GitHubRepo = strings.TrimSpace(globalCfg.GitHubRepo)
	}
	if globalCfg.Hub != "" {
		cfg.Hub = strings.TrimSpace(globalCfg.Hub)
	}
	if globalCfg.CustomURL != nil && globalCfg.CustomURL.BaseURL != "" {
		cfg.CustomURL = strings.TrimSpace(globalCfg.CustomURL.BaseURL)
	}

	// Layer 2: environment variables (SCION_CLI_UPDATE_*)
	if v := strings.TrimSpace(getenv("SCION_CLI_UPDATE_SOURCE")); v != "" {
		cfg.Source = v
	}
	if v := strings.TrimSpace(getenv("SCION_CLI_UPDATE_CHANNEL")); v != "" {
		cfg.Channel = v
	}
	if v := strings.TrimSpace(getenv("SCION_CLI_UPDATE_PIN")); v != "" {
		cfg.Pin = v
	}
	if v := strings.TrimSpace(getenv("SCION_CLI_UPDATE_AUTO_CHECK")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("invalid SCION_CLI_UPDATE_AUTO_CHECK=%q: %w", v, err)
		}
		cfg.AutoCheck = b
	}
	if v := strings.TrimSpace(getenv("SCION_CLI_UPDATE_AUTO_APPLY")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("invalid SCION_CLI_UPDATE_AUTO_APPLY=%q: %w", v, err)
		}
		cfg.AutoApply = b
	}
	if v := strings.TrimSpace(getenv("SCION_CLI_UPDATE_GITHUB_REPO")); v != "" {
		cfg.GitHubRepo = v
	}
	if v := strings.TrimSpace(getenv("SCION_CLI_UPDATE_CUSTOM_URL")); v != "" {
		cfg.CustomURL = v
	}

	// Layer 1: explicit CLI flags
	if v := strings.TrimSpace(flags.Source); v != "" {
		cfg.Source = v
	}
	if v := strings.TrimSpace(flags.Channel); v != "" {
		cfg.Channel = v
	}
	if v := strings.TrimSpace(flags.Version); v != "" {
		cfg.Version = v
	}
	if v := strings.TrimSpace(flags.CustomURL); v != "" {
		cfg.CustomURL = v
	}

	if err := validateEffectiveConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func validateEffectiveConfig(cfg *EffectiveConfig) error {
	switch cfg.Source {
	case SourceGitHub, SourceHub, SourceCustomURL:
	default:
		return fmt.Errorf("unsupported update source %q: must be github, hub, or custom_url", cfg.Source)
	}
	switch cfg.Channel {
	case "stable", "preview", "nightly":
	default:
		return fmt.Errorf("invalid update channel %q: must be stable, preview, or nightly", cfg.Channel)
	}
	if err := config.ValidateCLIUpdateGitHubRepo(cfg.GitHubRepo); err != nil {
		return err
	}
	if err := config.ValidateCLIUpdatePin(cfg.Pin); err != nil {
		return err
	}
	if cfg.Version != "" && !update.IsReleaseTag(cfg.Version) {
		return fmt.Errorf("invalid target version %q: must be a valid release tag", cfg.Version)
	}
	if cfg.CustomURL != "" {
		if err := config.ValidateCLIUpdateRemoteURL(cfg.CustomURL, false); err != nil {
			return fmt.Errorf("invalid custom_url: %w", err)
		}
	}
	return nil
}

// NewSource constructs the UpdateSource for cfg. It strictly enforces the
// no-silent-fallback rule: unsupported or not-yet-implemented sources fail
// closed with an actionable error instead of falling back to github.
func NewSource(cfg *EffectiveConfig) (UpdateSource, error) {
	if cfg == nil {
		return nil, fmt.Errorf("nil update configuration")
	}
	switch cfg.Source {
	case SourceGitHub:
		return &GitHubSource{Repo: cfg.GitHubRepo}, nil
	case SourceHub:
		return nil, fmt.Errorf("update source %q is not yet supported in this CLI build (no silent fallback to github); pass --source github to update from GitHub explicitly", SourceHub)
	case SourceCustomURL:
		return nil, fmt.Errorf("update source %q is not supported in this CLI build (no silent fallback to github); pass --source github to update from GitHub explicitly", SourceCustomURL)
	default:
		return nil, fmt.Errorf("unsupported update source %q", cfg.Source)
	}
}

// allowedTargets is the hardcoded 6-target release matrix.
var allowedTargets = map[string]string{
	"linux/amd64":   "scion-linux-amd64.tar.gz",
	"linux/arm64":   "scion-linux-arm64.tar.gz",
	"darwin/amd64":  "scion-darwin-amd64.tar.gz",
	"darwin/arm64":  "scion-darwin-arm64.tar.gz",
	"windows/amd64": "scion-windows-amd64.zip",
	"windows/arm64": "scion-windows-arm64.zip",
}

// AssetNameFor returns the release archive filename for (goos, goarch).
func AssetNameFor(goos, goarch string) (string, error) {
	name, ok := allowedTargets[goos+"/"+goarch]
	if !ok {
		return "", fmt.Errorf("unsupported platform %s/%s for CLI release assets", goos, goarch)
	}
	return name, nil
}

// BinaryNameFor returns the expected binary entry name inside a release archive.
func BinaryNameFor(goos string) string {
	if goos == "windows" {
		return "scion.exe"
	}
	return "scion"
}
