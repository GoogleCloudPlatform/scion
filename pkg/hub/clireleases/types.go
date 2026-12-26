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

// Package clireleases implements Hub-hosted CLI binary mirroring, admin upload,
// retention GC, and authenticated client download endpoints (ptone/scion#12743).
package clireleases

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
)

// Hub settings keys storing CLI release hosting configuration and catalog.
const (
	HubSettingSectionConfig  = "system.cli_releases_config"
	HubSettingSectionCatalog = "system.cli_releases_catalog"
)

// Hosting modes.
const (
	ModeMatchHub = "match_hub"
	ModePinned   = "pinned"
)

// Release origin values.
const (
	OriginGitHubMirror = "github_mirror"
	OriginAdminUpload  = "admin_upload"
)

// Size and retention bounds.
const (
	DefaultRetainedReleases = 3
	MinRetainedReleases     = 1
	MaxRetainedReleases     = 50

	MaxUploadBytes       int64 = 256 << 20 // 256 MiB
	MaxUncompressedBytes int64 = 256 << 20 // 256 MiB
	MaxChecksumsBytes    int64 = 1 << 20   // 1 MiB

	StoragePrefix = "cli-releases"

	ManifestSchemaVersion = 1
)

// Sentinel errors returned by Service methods.
var (
	ErrInvalidTag           = errors.New("invalid release tag")
	ErrInvalidTarget        = errors.New("unsupported platform target")
	ErrInvalidConfig        = errors.New("invalid CLI releases configuration")
	ErrInvalidArchive       = errors.New("invalid CLI release archive")
	ErrPayloadTooLarge      = errors.New("archive exceeds maximum size")
	ErrHostingDisabled      = errors.New("CLI release hosting is disabled")
	ErrNotFound             = errors.New("CLI release or asset not found")
	ErrConflict             = errors.New("concurrent modification conflict")
	ErrAdminUploadProtected = errors.New("cannot overwrite admin-uploaded release")
	ErrActiveRelease        = errors.New("cannot delete active CLI release")
	ErrStorageUnavailable   = errors.New("storage backend is not configured")
)

// Target describes one supported CLI platform archive in the hardcoded
// 6-target allowlist.
type Target struct {
	OS            string
	Arch          string
	Filename      string
	ArchiveFormat string // "tar.gz" or "zip"
	BinaryName    string // "scion" or "scion.exe"
	ContentType   string
}

// Key returns the canonical "<os>/<arch>" catalog key.
func (t Target) Key() string {
	return t.OS + "/" + t.Arch
}

// AllowedTargets is the ordered hardcoded 6-target allowlist.
var AllowedTargets = []Target{
	{OS: "linux", Arch: "amd64", Filename: "scion-linux-amd64.tar.gz", ArchiveFormat: "tar.gz", BinaryName: "scion", ContentType: "application/gzip"},
	{OS: "linux", Arch: "arm64", Filename: "scion-linux-arm64.tar.gz", ArchiveFormat: "tar.gz", BinaryName: "scion", ContentType: "application/gzip"},
	{OS: "darwin", Arch: "amd64", Filename: "scion-darwin-amd64.tar.gz", ArchiveFormat: "tar.gz", BinaryName: "scion", ContentType: "application/gzip"},
	{OS: "darwin", Arch: "arm64", Filename: "scion-darwin-arm64.tar.gz", ArchiveFormat: "tar.gz", BinaryName: "scion", ContentType: "application/gzip"},
	{OS: "windows", Arch: "amd64", Filename: "scion-windows-amd64.zip", ArchiveFormat: "zip", BinaryName: "scion.exe", ContentType: "application/zip"},
	{OS: "windows", Arch: "arm64", Filename: "scion-windows-arm64.zip", ArchiveFormat: "zip", BinaryName: "scion.exe", ContentType: "application/zip"},
}

var allowedTargetsByKey = func() map[string]Target {
	m := make(map[string]Target, len(AllowedTargets))
	for _, t := range AllowedTargets {
		m[t.Key()] = t
	}
	return m
}()

// LookupTarget validates (goos, goarch) against the hardcoded 6-target
// allowlist.
func LookupTarget(goos, goarch string) (Target, bool) {
	if goos == "" || goarch == "" || strings.ContainsAny(goos+goarch, "/\\.%+\x00") {
		return Target{}, false
	}
	t, ok := allowedTargetsByKey[goos+"/"+goarch]
	return t, ok
}

// ValidateTag validates tag using update.IsReleaseTag and explicitly rejects
// path traversal and control/special characters (/, \, .., %, +, NUL).
func ValidateTag(tag string) error {
	if tag == "" || strings.ContainsAny(tag, "/\\%+\x00") || strings.Contains(tag, "..") || !update.IsReleaseTag(tag) {
		return fmt.Errorf("%w: %q", ErrInvalidTag, tag)
	}
	return nil
}

// StorageTagPrefix validates tag and returns "cli-releases/<tag>/".
func StorageTagPrefix(tag string) (string, error) {
	if err := ValidateTag(tag); err != nil {
		return "", err
	}
	return StoragePrefix + "/" + tag + "/", nil
}

// StorageKeyChecksums validates tag and returns "cli-releases/<tag>/SHA256SUMS".
func StorageKeyChecksums(tag string) (string, error) {
	prefix, err := StorageTagPrefix(tag)
	if err != nil {
		return "", err
	}
	return prefix + "SHA256SUMS", nil
}

// StorageKeyAsset validates tag and (goos, goarch) and returns the allowlisted
// storage key "cli-releases/<tag>/<filename>".
func StorageKeyAsset(tag, goos, goarch string) (string, Target, error) {
	prefix, err := StorageTagPrefix(tag)
	if err != nil {
		return "", Target{}, err
	}
	target, ok := LookupTarget(goos, goarch)
	if !ok {
		return "", Target{}, fmt.Errorf("%w: %s/%s", ErrInvalidTarget, goos, goarch)
	}
	return prefix + target.Filename, target, nil
}

// Config is the system.cli_releases_config hub_settings JSON document.
type Config struct {
	Enabled          bool   `json:"enabled"`
	Mode             string `json:"mode"`                 // "match_hub" | "pinned"
	PinnedTag        string `json:"pinned_tag,omitempty"` // required when mode == "pinned"
	AutoMirror       bool   `json:"auto_mirror"`          // mirror Hub's running release automatically
	RetainedReleases int    `json:"retained_releases"`    // default 3
	UpdatedBy        string `json:"updated_by,omitempty"` // actor email or user ID
	UpdatedAt        string `json:"updated_at,omitempty"` // RFC3339 UTC
}

// DefaultConfig returns the default Config when no hub_settings row exists.
func DefaultConfig() Config {
	return Config{
		Enabled:          false,
		Mode:             ModeMatchHub,
		AutoMirror:       false,
		RetainedReleases: DefaultRetainedReleases,
	}
}

// Normalize fills in default values for zero fields.
func (c *Config) Normalize() {
	if c.Mode == "" {
		c.Mode = ModeMatchHub
	}
	if c.RetainedReleases <= 0 {
		c.RetainedReleases = DefaultRetainedReleases
	}
}

// Validate checks Config invariants.
func (c Config) Validate() error {
	switch c.Mode {
	case ModeMatchHub:
		if c.PinnedTag != "" {
			if err := ValidateTag(c.PinnedTag); err != nil {
				return fmt.Errorf("%w: pinned_tag: %v", ErrInvalidConfig, err)
			}
		}
	case ModePinned:
		if err := ValidateTag(c.PinnedTag); err != nil {
			return fmt.Errorf("%w: pinned_tag is required and must be a valid release tag when mode is %q", ErrInvalidConfig, ModePinned)
		}
	default:
		return fmt.Errorf("%w: mode must be %q or %q", ErrInvalidConfig, ModeMatchHub, ModePinned)
	}
	if c.RetainedReleases < MinRetainedReleases || c.RetainedReleases > MaxRetainedReleases {
		return fmt.Errorf("%w: retained_releases must be between %d and %d", ErrInvalidConfig, MinRetainedReleases, MaxRetainedReleases)
	}
	return nil
}

// Catalog is the system.cli_releases_catalog hub_settings JSON document.
type Catalog struct {
	Releases map[string]ReleaseRecord `json:"releases"`
}

// ReleaseRecord describes one hosted release tag in the catalog.
type ReleaseRecord struct {
	Tag         string                 `json:"tag"`
	Channel     string                 `json:"channel,omitempty"`
	PublishedAt string                 `json:"published_at,omitempty"`
	Origin      string                 `json:"origin"` // "github_mirror" | "admin_upload"
	Assets      map[string]AssetRecord `json:"assets"`
}

// AssetRecord describes one platform archive stored in storage.Storage.
type AssetRecord struct {
	Filename   string `json:"filename"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	StorageKey string `json:"storage_key"`
	UploadedBy string `json:"uploaded_by,omitempty"`
	UploadedAt string `json:"uploaded_at,omitempty"`
}

// ManifestResponse is the JSON payload returned by
// GET /api/v1/cli-releases/manifest.
type ManifestResponse struct {
	SchemaVersion int                      `json:"schema_version"`
	HubVersion    string                   `json:"hub_version"`
	Version       string                   `json:"version"`
	Channel       string                   `json:"channel"`
	PublishedAt   string                   `json:"published_at,omitempty"`
	Origin        string                   `json:"origin"`
	ChecksumsURL  string                   `json:"checksums_url"`
	Assets        map[string]ManifestAsset `json:"assets"`
}

// ManifestAsset is one platform entry in ManifestResponse.
type ManifestAsset struct {
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	URL      string `json:"url"`
}

// AdminStatusResponse is returned by GET /api/v1/admin/maintenance/cli-releases.
type AdminStatusResponse struct {
	Config          Config                   `json:"config"`
	ConfigRevision  int64                    `json:"config_revision"`
	HubVersion      string                   `json:"hub_version"`
	ActiveTag       string                   `json:"active_tag"`
	CatalogRevision int64                    `json:"catalog_revision"`
	Releases        map[string]ReleaseRecord `json:"releases"`
}

// AuditEventKind defines the kind of CLI release audit event.
type AuditEventKind string

const (
	AuditKindConfigChanged   AuditEventKind = "config_changed"
	AuditKindMirrorStarted   AuditEventKind = "mirror_started"
	AuditKindMirrorCompleted AuditEventKind = "mirror_completed"
	AuditKindMirrorFailed    AuditEventKind = "mirror_failed"
	AuditKindAssetUploaded   AuditEventKind = "asset_uploaded"
	AuditKindReleaseDeleted  AuditEventKind = "release_deleted"
)

// AuditEvent represents an auditable CLI release hosting event.
type AuditEvent struct {
	Kind      AuditEventKind `json:"kind"`
	Actor     string         `json:"actor"`
	ActorID   string         `json:"actorId,omitempty"`
	Tag       string         `json:"tag,omitempty"`
	OS        string         `json:"os,omitempty"`
	Arch      string         `json:"arch,omitempty"`
	SHA256    string         `json:"sha256,omitempty"`
	Size      int64          `json:"size,omitempty"`
	Origin    string         `json:"origin,omitempty"`
	Force     bool           `json:"force,omitempty"`
	Error     string         `json:"error,omitempty"`
	Timestamp time.Time      `json:"timestamp"`
}

var (
	urlTokenRE    = regexp.MustCompile(`https?://[^\s"'<>]+`)
	bearerTokenRE = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]+`)
)

// RedactURL strips userinfo, query parameters, and fragments from a URL string
// so credentials (jwt=, sig=, token=, user:pass@) are never logged or returned.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<redacted-url>"
	}
	u.User = nil
	if u.RawQuery != "" {
		u.RawQuery = ""
	}
	u.Fragment = ""
	return u.String()
}

// RedactErrorString redacts URL userinfo/query strings and Bearer tokens from
// free-form error messages before logging or audit emission.
func RedactErrorString(s string) string {
	s = urlTokenRE.ReplaceAllStringFunc(s, RedactURL)
	s = bearerTokenRE.ReplaceAllString(s, "Bearer <redacted>")
	return s
}
