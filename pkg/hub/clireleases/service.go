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

package clireleases

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/maintenance"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
)

const (
	defaultGitHubRepo      = "GoogleCloudPlatform/scion"
	defaultDownloadTimeout = 5 * time.Minute
)

var validGitHubRepoRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+$`)

func isValidGitHubRepo(repo string) bool {
	return validGitHubRepoRE.MatchString(repo) && !strings.Contains(repo, "..")
}

// HubSettingStore is the minimal subset of store.Store needed by Service.
type HubSettingStore interface {
	GetHubSetting(ctx context.Context, section string) (*store.HubSetting, error)
	UpsertHubSetting(ctx context.Context, section string, value json.RawMessage, updatedBy string, expectedRevision int64, source string) (*store.HubSetting, error)
}

// Deps supplies Hub server dependencies to Service without importing pkg/hub.
type Deps interface {
	ExperimentEnabled(name string) bool
	Store() HubSettingStore
	Storage() storage.Storage
	HubVersion() string
	GitHubRepo() string
	ReleaseSource() maintenance.ReleaseSource
	DownloadClient() *http.Client
	Audit(ctx context.Context, event *AuditEvent)
	Logger() *slog.Logger
	Now() time.Time
}

// hostingEnabledCacheTTL bounds how long IsHostingEnabled caches
// system.cli_releases_config.enabled in memory so authenticated API requests
// do not query hub_settings on every call. UpdateConfig invalidates it
// immediately.
const hostingEnabledCacheTTL = 5 * time.Second

// Service manages Hub-hosted CLI release configuration, catalog, mirroring,
// admin uploads, downloads, and retention GC.
type Service struct {
	deps Deps

	hostingCacheMu  sync.RWMutex
	hostingCached   bool
	hostingEnabled  bool
	hostingCachedAt time.Time
}

// releaseWriteMu serializes in-process storage writes and catalog CAS commits
// (supplemented by store.AdvisoryLocker on multi-replica backends).
var releaseWriteMu sync.Mutex

// withReleaseWriteLock serializes storage writes and catalog CAS commits across
// both local goroutines and multi-replica Postgres instances.
func (s *Service) withReleaseWriteLock(ctx context.Context, fn func() error) error {
	releaseWriteMu.Lock()
	defer releaseWriteMu.Unlock()

	if locker, ok := s.deps.Store().(store.AdvisoryLocker); ok {
		acquired, release, err := locker.TryAdvisoryLock(ctx, store.LockCLIReleaseWrite)
		if err != nil {
			return fmt.Errorf("acquire CLI release write lock: %w", err)
		}
		if !acquired {
			return ErrConflict
		}
		defer func() { _ = release() }()
	}
	return fn()
}

// NewService constructs a Service backed by deps.
func NewService(deps Deps) *Service {
	return &Service{deps: deps}
}

func (s *Service) log() *slog.Logger {
	if s.deps != nil && s.deps.Logger() != nil {
		return s.deps.Logger()
	}
	return slog.Default()
}

func (s *Service) now() time.Time {
	if s.deps != nil {
		if t := s.deps.Now(); !t.IsZero() {
			return t.UTC()
		}
	}
	return time.Now().UTC()
}

func (s *Service) hubVersion() string {
	if s.deps != nil {
		if v := strings.TrimSpace(s.deps.HubVersion()); v != "" {
			return v
		}
	}
	return strings.TrimSpace(version.Version)
}

func (s *Service) githubRepo() string {
	if s.deps != nil {
		if r := strings.TrimSpace(s.deps.GitHubRepo()); r != "" {
			return r
		}
	}
	return defaultGitHubRepo
}

func (s *Service) audit(ctx context.Context, ev *AuditEvent) {
	if s.deps == nil || ev == nil {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = s.now()
	}
	if ev.Error != "" {
		ev.Error = RedactErrorString(ev.Error)
	}
	s.deps.Audit(ctx, ev)
}

func (s *Service) requireStorage() (storage.Storage, error) {
	if s.deps == nil || s.deps.Storage() == nil {
		return nil, ErrStorageUnavailable
	}
	return s.deps.Storage(), nil
}

// IsHostingEnabled reports whether both the hub.cli_releases experiment and
// system.cli_releases_config.enabled are currently enabled. The config lookup
// is cached in memory for hostingEnabledCacheTTL and invalidated immediately
// on UpdateConfig.
func (s *Service) IsHostingEnabled(ctx context.Context) bool {
	if s == nil || s.deps == nil || !s.deps.ExperimentEnabled(experiments.HubCLIReleases) {
		return false
	}
	if s.deps.Store() == nil {
		return false
	}
	now := s.now()
	s.hostingCacheMu.RLock()
	if s.hostingCached && now.Sub(s.hostingCachedAt) < hostingEnabledCacheTTL && now.Sub(s.hostingCachedAt) >= 0 {
		val := s.hostingEnabled
		s.hostingCacheMu.RUnlock()
		return val
	}
	s.hostingCacheMu.RUnlock()

	cfg, _, err := s.GetConfig(ctx)
	if err != nil {
		return false
	}
	s.hostingCacheMu.Lock()
	s.hostingCached = true
	s.hostingEnabled = cfg.Enabled
	s.hostingCachedAt = now
	s.hostingCacheMu.Unlock()
	return cfg.Enabled
}

// invalidateHostingCache clears the in-memory IsHostingEnabled TTL cache.
func (s *Service) invalidateHostingCache() {
	s.hostingCacheMu.Lock()
	s.hostingCached = false
	s.hostingEnabled = false
	s.hostingCachedAt = time.Time{}
	s.hostingCacheMu.Unlock()
}

// GetConfig reads system.cli_releases_config and its CAS revision.
// When absent, it returns DefaultConfig() with revision 0.
func (s *Service) GetConfig(ctx context.Context) (Config, int64, error) {
	row, err := s.deps.Store().GetHubSetting(ctx, HubSettingSectionConfig)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return DefaultConfig(), 0, nil
		}
		return Config{}, 0, err
	}
	var cfg Config
	if err := json.Unmarshal(row.Value, &cfg); err != nil {
		s.log().Warn("Ignoring unreadable cli_releases_config setting", "error", RedactErrorString(err.Error()))
		return DefaultConfig(), row.Revision, nil
	}
	cfg.Normalize()
	return cfg, row.Revision, nil
}

// UpdateConfigRequest describes a PUT /api/v1/admin/maintenance/cli-releases/config payload.
type UpdateConfigRequest struct {
	Enabled          *bool   `json:"enabled"`
	Mode             *string `json:"mode,omitempty"`
	PinnedTag        *string `json:"pinned_tag,omitempty"`
	AutoMirror       *bool   `json:"auto_mirror,omitempty"`
	RetainedReleases *int    `json:"retained_releases,omitempty"`
	ExpectedRevision *int64  `json:"expected_revision,omitempty"`
}

// UpdateConfig validates and CAS-commits system.cli_releases_config.
func (s *Service) UpdateConfig(ctx context.Context, req UpdateConfigRequest, actor, updatedBy string) (Config, int64, error) {
	existing, rev, err := s.GetConfig(ctx)
	if err != nil {
		return Config{}, 0, err
	}
	if req.ExpectedRevision != nil {
		rev = *req.ExpectedRevision
	}

	next := existing
	if req.Enabled != nil {
		next.Enabled = *req.Enabled
	}
	if req.Mode != nil {
		next.Mode = strings.TrimSpace(*req.Mode)
	}
	if req.PinnedTag != nil {
		next.PinnedTag = strings.TrimSpace(*req.PinnedTag)
	}
	if req.AutoMirror != nil {
		next.AutoMirror = *req.AutoMirror
	}
	if req.RetainedReleases != nil {
		next.RetainedReleases = *req.RetainedReleases
	}
	next.Normalize()
	if err := next.Validate(); err != nil {
		return Config{}, 0, err
	}

	now := s.now()
	next.UpdatedBy = actor
	next.UpdatedAt = now.UTC().Format(time.RFC3339)

	raw, err := json.Marshal(next)
	if err != nil {
		return Config{}, 0, fmt.Errorf("marshal %s: %w", HubSettingSectionConfig, err)
	}
	written, err := s.deps.Store().UpsertHubSetting(ctx, HubSettingSectionConfig, json.RawMessage(raw), updatedBy, rev, "managed")
	if err != nil {
		if errors.Is(err, store.ErrRevisionConflict) {
			return Config{}, 0, ErrConflict
		}
		return Config{}, 0, err
	}

	s.invalidateHostingCache()

	s.audit(ctx, &AuditEvent{
		Kind:      AuditKindConfigChanged,
		Actor:     actor,
		ActorID:   updatedBy,
		Tag:       s.ActiveTag(next),
		Timestamp: now,
	})
	return next, written.Revision, nil
}

// GetCatalog reads system.cli_releases_catalog and its CAS revision.
func (s *Service) GetCatalog(ctx context.Context) (Catalog, int64, error) {
	row, err := s.deps.Store().GetHubSetting(ctx, HubSettingSectionCatalog)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return Catalog{Releases: map[string]ReleaseRecord{}}, 0, nil
		}
		return Catalog{}, 0, err
	}
	var cat Catalog
	if err := json.Unmarshal(row.Value, &cat); err != nil {
		s.log().Warn("Ignoring unreadable cli_releases_catalog setting", "error", RedactErrorString(err.Error()))
		return Catalog{Releases: map[string]ReleaseRecord{}}, row.Revision, nil
	}
	if cat.Releases == nil {
		cat.Releases = map[string]ReleaseRecord{}
	}
	return cat, row.Revision, nil
}

func (s *Service) writeCatalogCAS(ctx context.Context, cat Catalog, updatedBy string, expectedRevision int64) (int64, error) {
	if cat.Releases == nil {
		cat.Releases = map[string]ReleaseRecord{}
	}
	raw, err := json.Marshal(cat)
	if err != nil {
		return 0, fmt.Errorf("marshal %s: %w", HubSettingSectionCatalog, err)
	}
	written, err := s.deps.Store().UpsertHubSetting(ctx, HubSettingSectionCatalog, json.RawMessage(raw), updatedBy, expectedRevision, "managed")
	if err != nil {
		if errors.Is(err, store.ErrRevisionConflict) {
			return 0, ErrConflict
		}
		return 0, err
	}
	return written.Revision, nil
}

// ActiveTag returns the currently active CLI release tag for cfg, or "" if
// mode is match_hub and the running Hub version is not a valid release tag.
func (s *Service) ActiveTag(cfg Config) string {
	cfg.Normalize()
	if cfg.Mode == ModePinned {
		if ValidateTag(cfg.PinnedTag) == nil {
			return cfg.PinnedTag
		}
		return ""
	}
	hv := s.hubVersion()
	if ValidateTag(hv) == nil {
		return hv
	}
	return ""
}

// GetAdminStatus returns the combined config, active tag, and catalog for admin UI/API.
func (s *Service) GetAdminStatus(ctx context.Context) (*AdminStatusResponse, error) {
	cfg, cfgRev, err := s.GetConfig(ctx)
	if err != nil {
		return nil, err
	}
	cat, catRev, err := s.GetCatalog(ctx)
	if err != nil {
		return nil, err
	}
	return &AdminStatusResponse{
		Config:          cfg,
		ConfigRevision:  cfgRev,
		HubVersion:      s.hubVersion(),
		ActiveTag:       s.ActiveTag(cfg),
		CatalogRevision: catRev,
		Releases:        cat.Releases,
	}, nil
}

// ResolveManifest returns the client-facing manifest for requestedTag (or the
// active tag when requestedTag is empty).
func (s *Service) ResolveManifest(ctx context.Context, requestedTag string) (*ManifestResponse, error) {
	if requestedTag != "" {
		if err := ValidateTag(requestedTag); err != nil {
			return nil, err
		}
	}
	cfg, _, err := s.GetConfig(ctx)
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return nil, ErrHostingDisabled
	}

	tag := requestedTag
	if tag == "" {
		tag = s.ActiveTag(cfg)
	}
	if tag == "" {
		return nil, ErrNotFound
	}
	if err := ValidateTag(tag); err != nil {
		return nil, err
	}

	cat, _, err := s.GetCatalog(ctx)
	if err != nil {
		return nil, err
	}
	rec, ok := cat.Releases[tag]
	if !ok {
		return nil, ErrNotFound
	}

	assets := make(map[string]ManifestAsset, len(rec.Assets))
	for _, t := range AllowedTargets {
		a, exists := rec.Assets[t.Key()]
		if !exists {
			continue
		}
		assets[t.Key()] = ManifestAsset{
			Filename: t.Filename,
			Size:     a.Size,
			SHA256:   a.SHA256,
			URL:      fmt.Sprintf("/api/v1/cli-releases/%s/assets/%s/%s", tag, t.OS, t.Arch),
		}
	}
	return &ManifestResponse{
		SchemaVersion: ManifestSchemaVersion,
		HubVersion:    s.hubVersion(),
		Version:       rec.Tag,
		Channel:       rec.Channel,
		PublishedAt:   rec.PublishedAt,
		Origin:        rec.Origin,
		ChecksumsURL:  fmt.Sprintf("/api/v1/cli-releases/%s/SHA256SUMS", tag),
		Assets:        assets,
	}, nil
}

// OpenChecksums validates tag, verifies hosting is enabled and the release
// exists in the catalog, and opens SHA256SUMS from storage.Storage.
func (s *Service) OpenChecksums(ctx context.Context, tag string) (io.ReadCloser, *storage.Object, error) {
	// Validate tag BEFORE touching storage.Storage.
	key, err := StorageKeyChecksums(tag)
	if err != nil {
		return nil, nil, err
	}
	cfg, _, err := s.GetConfig(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !cfg.Enabled {
		return nil, nil, ErrHostingDisabled
	}
	cat, _, err := s.GetCatalog(ctx)
	if err != nil {
		return nil, nil, err
	}
	if _, ok := cat.Releases[tag]; !ok {
		return nil, nil, ErrNotFound
	}
	st, err := s.requireStorage()
	if err != nil {
		return nil, nil, err
	}
	rc, obj, err := st.Download(ctx, key)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, err
	}
	return rc, obj, nil
}

// OpenAsset validates tag and (goos, goarch), verifies hosting is enabled and
// the asset exists in the catalog, and opens the archive from storage.Storage.
func (s *Service) OpenAsset(ctx context.Context, tag, goos, goarch string) (io.ReadCloser, *storage.Object, Target, AssetRecord, error) {
	// Validate tag and (os, arch) BEFORE touching storage.Storage.
	key, target, err := StorageKeyAsset(tag, goos, goarch)
	if err != nil {
		return nil, nil, Target{}, AssetRecord{}, err
	}
	cfg, _, err := s.GetConfig(ctx)
	if err != nil {
		return nil, nil, Target{}, AssetRecord{}, err
	}
	if !cfg.Enabled {
		return nil, nil, Target{}, AssetRecord{}, ErrHostingDisabled
	}
	cat, _, err := s.GetCatalog(ctx)
	if err != nil {
		return nil, nil, Target{}, AssetRecord{}, err
	}
	rec, ok := cat.Releases[tag]
	if !ok {
		return nil, nil, Target{}, AssetRecord{}, ErrNotFound
	}
	asset, ok := rec.Assets[target.Key()]
	if !ok {
		return nil, nil, Target{}, AssetRecord{}, ErrNotFound
	}
	st, err := s.requireStorage()
	if err != nil {
		return nil, nil, Target{}, AssetRecord{}, err
	}
	rc, obj, err := st.Download(ctx, key)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil, Target{}, AssetRecord{}, ErrNotFound
		}
		return nil, nil, Target{}, AssetRecord{}, err
	}
	return rc, obj, target, asset, nil
}

// UploadAsset validates tag, target, size, and single-entry archive structure,
// uploads the archive and updated SHA256SUMS to storage.Storage (write-before-publish),
// CAS-commits the catalog with origin="admin_upload", emits an audit event, and
// runs best-effort retention GC.
func (s *Service) UploadAsset(ctx context.Context, tag, goos, goarch string, body io.Reader, actor, updatedBy string) (*ReleaseRecord, AssetRecord, error) {
	// Validate tag and (os, arch) BEFORE reading body or touching storage.
	assetKey, target, err := StorageKeyAsset(tag, goos, goarch)
	if err != nil {
		return nil, AssetRecord{}, err
	}
	checksumsKey, err := StorageKeyChecksums(tag)
	if err != nil {
		return nil, AssetRecord{}, err
	}

	tmp, err := os.CreateTemp("", "scion-cli-upload-*")
	if err != nil {
		return nil, AssetRecord{}, fmt.Errorf("create upload staging file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()

	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(body, MaxUploadBytes+1))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, AssetRecord{}, fmt.Errorf("%w: exceeds %d bytes", ErrPayloadTooLarge, MaxUploadBytes)
		}
		return nil, AssetRecord{}, fmt.Errorf("read uploaded archive: %w", err)
	}
	if n > MaxUploadBytes {
		return nil, AssetRecord{}, fmt.Errorf("%w: exceeds %d bytes", ErrPayloadTooLarge, MaxUploadBytes)
	}
	if n == 0 {
		return nil, AssetRecord{}, fmt.Errorf("%w: empty upload body", ErrInvalidArchive)
	}

	// Validate archive structure BEFORE calling storage.Storage.Upload.
	if err := ValidateArchive(tmp, n, target); err != nil {
		return nil, AssetRecord{}, err
	}

	st, err := s.requireStorage()
	if err != nil {
		return nil, AssetRecord{}, err
	}

	sum := hex.EncodeToString(hasher.Sum(nil))
	now := s.now()

	var committedRec ReleaseRecord
	var committedAsset AssetRecord
	err = s.withReleaseWriteLock(ctx, func() error {
		cat, rev, err := s.GetCatalog(ctx)
		if err != nil {
			return err
		}
		rec := cat.Releases[tag]
		if rec.Tag == "" {
			rec.Tag = tag
			rec.Channel = update.DetectChannel(tag)
			rec.PublishedAt = now.UTC().Format(time.RFC3339)
		}
		rec.Origin = OriginAdminUpload
		if rec.Assets == nil {
			rec.Assets = map[string]AssetRecord{}
		}
		_, hadExistingAsset := rec.Assets[target.Key()]

		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("rewind upload staging file: %w", err)
		}
		// Write-before-publish: upload archive blob before committing catalog.
		if _, err := st.Upload(ctx, assetKey, tmp, storage.UploadOptions{
			ContentType:        target.ContentType,
			ContentDisposition: fmt.Sprintf("attachment; filename=%q", target.Filename),
		}); err != nil {
			return fmt.Errorf("upload archive blob: %w", err)
		}

		assetRec := AssetRecord{
			Filename:   target.Filename,
			Size:       n,
			SHA256:     sum,
			StorageKey: assetKey,
			UploadedBy: actor,
			UploadedAt: now.UTC().Format(time.RFC3339),
		}
		rec.Assets[target.Key()] = assetRec
		cat.Releases[tag] = rec

		if _, err := s.writeCatalogCAS(ctx, cat, updatedBy, rev); err != nil {
			if !hadExistingAsset {
				_ = st.Delete(ctx, assetKey)
			}
			return err
		}

		// Regenerate canonical SHA256SUMS from the committed catalog under the
		// write lock so a failed CAS never clobbers SHA256SUMS and concurrent
		// uploads of sibling targets always merge cleanly.
		sumsContent := formatChecksums(rec.Assets)
		if _, err := st.Upload(ctx, checksumsKey, bytes.NewReader(sumsContent), storage.UploadOptions{
			ContentType:        "text/plain; charset=utf-8",
			ContentDisposition: `attachment; filename="SHA256SUMS"`,
		}); err != nil {
			return fmt.Errorf("upload SHA256SUMS: %w", err)
		}

		committedRec = rec
		committedAsset = assetRec
		return nil
	})
	if err != nil {
		return nil, AssetRecord{}, err
	}

	s.invalidateHostingCache()

	s.audit(ctx, &AuditEvent{
		Kind:      AuditKindAssetUploaded,
		Actor:     actor,
		ActorID:   updatedBy,
		Tag:       tag,
		OS:        target.OS,
		Arch:      target.Arch,
		SHA256:    sum,
		Size:      n,
		Origin:    OriginAdminUpload,
		Timestamp: now,
	})

	if gcErr := s.RunRetentionGC(ctx, updatedBy); gcErr != nil {
		s.log().Warn("CLI releases retention GC after upload failed", "tag", tag, "error", RedactErrorString(gcErr.Error()))
	}

	return &committedRec, committedAsset, nil
}

// MirrorRelease mirrors all 6 CLI platform archives and SHA256SUMS for tag
// from GitHub Releases into storage.Storage. If tag is empty, it defaults to
// the Hub's running version.Version. It NEVER overwrites an existing
// origin="admin_upload" tag.
func (s *Service) MirrorRelease(ctx context.Context, tag, actor, updatedBy string) (*ReleaseRecord, error) {
	if tag == "" {
		tag = s.hubVersion()
	}
	// Validate tag BEFORE touching storage or network.
	checksumsKey, err := StorageKeyChecksums(tag)
	if err != nil {
		return nil, err
	}

	// Check catalog first to refuse overwriting an admin_upload tag immediately.
	cat, _, err := s.GetCatalog(ctx)
	if err != nil {
		return nil, err
	}
	if existing, ok := cat.Releases[tag]; ok && existing.Origin == OriginAdminUpload {
		return nil, fmt.Errorf("%w: %s", ErrAdminUploadProtected, tag)
	}

	st, err := s.requireStorage()
	if err != nil {
		return nil, err
	}
	relSrc := s.deps.ReleaseSource()
	if relSrc == nil {
		return nil, fmt.Errorf("release source is not configured")
	}

	s.invalidateHostingCache()

	s.audit(ctx, &AuditEvent{
		Kind:      AuditKindMirrorStarted,
		Actor:     actor,
		ActorID:   updatedBy,
		Tag:       tag,
		Origin:    OriginGitHubMirror,
		Timestamp: s.now(),
	})

	rec, err := s.mirrorReleaseInner(ctx, st, relSrc, tag, checksumsKey, actor, updatedBy)
	if err != nil {
		s.invalidateHostingCache()

		s.audit(ctx, &AuditEvent{
			Kind:      AuditKindMirrorFailed,
			Actor:     actor,
			ActorID:   updatedBy,
			Tag:       tag,
			Origin:    OriginGitHubMirror,
			Error:     RedactErrorString(err.Error()),
			Timestamp: s.now(),
		})
		return nil, err
	}

	s.invalidateHostingCache()

	s.audit(ctx, &AuditEvent{
		Kind:      AuditKindMirrorCompleted,
		Actor:     actor,
		ActorID:   updatedBy,
		Tag:       tag,
		Origin:    OriginGitHubMirror,
		Timestamp: s.now(),
	})

	if gcErr := s.RunRetentionGC(ctx, updatedBy); gcErr != nil {
		s.log().Warn("CLI releases retention GC after mirror failed", "tag", tag, "error", RedactErrorString(gcErr.Error()))
	}

	return rec, nil
}

func (s *Service) mirrorReleaseInner(
	ctx context.Context,
	st storage.Storage,
	relSrc maintenance.ReleaseSource,
	tag, checksumsKey, actor, updatedBy string,
) (*ReleaseRecord, error) {
	rel, err := relSrc.ReleaseByTag(ctx, tag)
	if err != nil {
		if errors.Is(err, maintenance.ErrReleaseNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, tag)
		}
		return nil, fmt.Errorf("lookup release %s: %w", tag, err)
	}
	if rel.Draft {
		return nil, fmt.Errorf("%w: release %s is a draft", ErrNotFound, tag)
	}

	repo := s.githubRepo()
	if !isValidGitHubRepo(repo) {
		return nil, fmt.Errorf("invalid GitHub repo %q (want owner/name)", repo)
	}
	sumsAsset, ok := rel.Asset(maintenance.ChecksumsAssetName)
	if !ok {
		return nil, fmt.Errorf("release %s is missing %s", tag, maintenance.ChecksumsAssetName)
	}
	if err := maintenance.CheckAssetURL(repo, tag, sumsAsset.URL); err != nil {
		return nil, fmt.Errorf("checksums URL check failed: %w", err)
	}

	dlClient := s.hardenedDownloadClient()
	var sumsBuf bytes.Buffer
	if _, err := fetchCappedNoAuth(ctx, dlClient, sumsAsset.URL, MaxChecksumsBytes, &sumsBuf); err != nil {
		return nil, fmt.Errorf("download %s: %w", maintenance.ChecksumsAssetName, err)
	}
	sumsBytes := sumsBuf.Bytes()

	now := s.now()
	publishedAt := now.UTC().Format(time.RFC3339)
	if !rel.PublishedAt.IsZero() {
		publishedAt = rel.PublishedAt.UTC().Format(time.RFC3339)
	}

	// Download and verify all archives into local staging files BEFORE touching
	// storage.Storage so a concurrent admin_upload can never be clobbered.
	type stagedAsset struct {
		target   Target
		assetKey string
		tmpPath  string
		size     int64
		sha256   string
	}
	staged := make([]stagedAsset, 0, len(AllowedTargets))
	defer func() {
		for _, sa := range staged {
			_ = os.Remove(sa.tmpPath)
		}
	}()

	for _, target := range AllowedTargets {
		assetKey, _, err := StorageKeyAsset(tag, target.OS, target.Arch)
		if err != nil {
			return nil, err
		}
		ghAsset, ok := rel.Asset(target.Filename)
		if !ok {
			return nil, fmt.Errorf("release %s is missing asset %s", tag, target.Filename)
		}
		if err := maintenance.CheckAssetURL(repo, tag, ghAsset.URL); err != nil {
			return nil, fmt.Errorf("asset %s URL check failed: %w", target.Filename, err)
		}
		wantSHA, err := maintenance.ExpectedChecksum(sumsBytes, target.Filename)
		if err != nil {
			return nil, fmt.Errorf("checksum lookup for %s: %w", target.Filename, err)
		}

		tmp, err := os.CreateTemp("", "scion-cli-mirror-*")
		if err != nil {
			return nil, fmt.Errorf("create mirror staging file: %w", err)
		}
		tmpPath := tmp.Name()

		hasher := sha256.New()
		size, dlErr := fetchCappedNoAuth(ctx, dlClient, ghAsset.URL, MaxUploadBytes, io.MultiWriter(tmp, hasher))
		if dlErr != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			return nil, fmt.Errorf("download %s: %w", target.Filename, dlErr)
		}
		gotSHA := hex.EncodeToString(hasher.Sum(nil))
		if subtle.ConstantTimeCompare([]byte(strings.ToLower(gotSHA)), []byte(strings.ToLower(wantSHA))) != 1 {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			return nil, fmt.Errorf("checksum mismatch for %s: got %s, want %s", target.Filename, gotSHA, wantSHA)
		}
		if err := ValidateArchive(tmp, size, target); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			return nil, fmt.Errorf("archive validation failed for %s: %w", target.Filename, err)
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return nil, fmt.Errorf("close staged %s: %w", target.Filename, err)
		}
		staged = append(staged, stagedAsset{
			target:   target,
			assetKey: assetKey,
			tmpPath:  tmpPath,
			size:     size,
			sha256:   strings.ToLower(gotSHA),
		})
	}

	// Acquire the shared release-write lock, re-check admin_upload BEFORE any
	// storage.Upload, and hold the lock through the catalog CAS commit.
	var committed ReleaseRecord
	err = s.withReleaseWriteLock(ctx, func() error {
		cat, rev, err := s.GetCatalog(ctx)
		if err != nil {
			return err
		}
		if existing, ok := cat.Releases[tag]; ok && existing.Origin == OriginAdminUpload {
			return fmt.Errorf("%w: %s", ErrAdminUploadProtected, tag)
		}

		assets := make(map[string]AssetRecord, len(staged))
		for _, sa := range staged {
			f, err := os.Open(sa.tmpPath)
			if err != nil {
				return fmt.Errorf("open staged %s: %w", sa.target.Filename, err)
			}
			_, upErr := st.Upload(ctx, sa.assetKey, f, storage.UploadOptions{
				ContentType:        sa.target.ContentType,
				ContentDisposition: fmt.Sprintf("attachment; filename=%q", sa.target.Filename),
			})
			_ = f.Close()
			if upErr != nil {
				return fmt.Errorf("upload %s to storage: %w", sa.target.Filename, upErr)
			}
			assets[sa.target.Key()] = AssetRecord{
				Filename:   sa.target.Filename,
				Size:       sa.size,
				SHA256:     sa.sha256,
				StorageKey: sa.assetKey,
				UploadedBy: actor,
				UploadedAt: now.UTC().Format(time.RFC3339),
			}
		}

		canonicalSums := formatChecksums(assets)
		if _, err := st.Upload(ctx, checksumsKey, bytes.NewReader(canonicalSums), storage.UploadOptions{
			ContentType:        "text/plain; charset=utf-8",
			ContentDisposition: `attachment; filename="SHA256SUMS"`,
		}); err != nil {
			return fmt.Errorf("upload %s to storage: %w", maintenance.ChecksumsAssetName, err)
		}

		rec := ReleaseRecord{
			Tag:         tag,
			Channel:     update.DetectChannel(tag),
			PublishedAt: publishedAt,
			Origin:      OriginGitHubMirror,
			Assets:      assets,
		}
		cat.Releases[tag] = rec
		if _, err := s.writeCatalogCAS(ctx, cat, updatedBy, rev); err != nil {
			return err
		}
		committed = rec
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &committed, nil
}

// DeleteRelease removes tag from the catalog (CAS-first) and deletes its
// storage prefix. Refuses to delete the active tag when hosting is enabled
// unless force is true.
func (s *Service) DeleteRelease(ctx context.Context, tag string, force bool, actor, updatedBy string) error {
	// Validate tag BEFORE touching storage.Storage.
	prefix, err := StorageTagPrefix(tag)
	if err != nil {
		return err
	}
	cfg, _, err := s.GetConfig(ctx)
	if err != nil {
		return err
	}
	err = s.withReleaseWriteLock(ctx, func() error {
		cat, rev, err := s.GetCatalog(ctx)
		if err != nil {
			return err
		}
		if _, ok := cat.Releases[tag]; !ok {
			return ErrNotFound
		}
		activeTag := s.ActiveTag(cfg)
		if cfg.Enabled && tag == activeTag && !force {
			return fmt.Errorf("%w: %s (pass force=true or disable hosting first)", ErrActiveRelease, tag)
		}

		delete(cat.Releases, tag)
		if _, err := s.writeCatalogCAS(ctx, cat, updatedBy, rev); err != nil {
			return err
		}

		if st, err := s.requireStorage(); err == nil {
			if delErr := st.DeletePrefix(ctx, prefix); delErr != nil && !errors.Is(delErr, storage.ErrNotFound) {
				s.log().Warn("Failed to delete CLI release storage prefix after catalog removal",
					"tag", tag, "error", RedactErrorString(delErr.Error()))
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	s.invalidateHostingCache()

	s.audit(ctx, &AuditEvent{
		Kind:      AuditKindReleaseDeleted,
		Actor:     actor,
		ActorID:   updatedBy,
		Tag:       tag,
		Force:     force,
		Timestamp: s.now(),
	})
	return nil
}

// RunRetentionGC CAS-removes releases beyond config.RetainedReleases first,
// then deletes their unreferenced storage prefixes. It NEVER deletes the
// active tag or the Hub's running version.Version.
func (s *Service) RunRetentionGC(ctx context.Context, updatedBy string) error {
	cfg, _, err := s.GetConfig(ctx)
	if err != nil {
		return err
	}
	retained := cfg.RetainedReleases
	if retained < MinRetainedReleases {
		retained = DefaultRetainedReleases
	}
	var toDelete []string
	err = s.withReleaseWriteLock(ctx, func() error {
		cat, rev, err := s.GetCatalog(ctx)
		if err != nil {
			return err
		}
		if len(cat.Releases) <= retained {
			return nil
		}

		activeTag := s.ActiveTag(cfg)
		runningTag := s.hubVersion()

		protected := map[string]bool{}
		if activeTag != "" {
			protected[activeTag] = true
		}
		if runningTag != "" && ValidateTag(runningTag) == nil {
			protected[runningTag] = true
		}

		records := make([]ReleaseRecord, 0, len(cat.Releases))
		for _, rec := range cat.Releases {
			records = append(records, rec)
		}
		// Sort newest-first so we retain the most recent releases.
		sort.Slice(records, func(i, j int) bool {
			ti, ei := time.Parse(time.RFC3339, records[i].PublishedAt)
			tj, ej := time.Parse(time.RFC3339, records[j].PublishedAt)
			if ei == nil && ej == nil && !ti.Equal(tj) {
				return ti.After(tj)
			}
			if cmp := update.Compare(records[j].Tag, records[i].Tag); cmp == update.ClassUpgrade || cmp == update.ClassSwitchNewer {
				return true
			}
			if cmp := update.Compare(records[i].Tag, records[j].Tag); cmp == update.ClassUpgrade || cmp == update.ClassSwitchNewer {
				return false
			}
			return records[i].Tag > records[j].Tag
		})

		keep := make(map[string]bool, retained+len(protected))
		for tag := range protected {
			if _, exists := cat.Releases[tag]; exists {
				keep[tag] = true
			}
		}
		for _, rec := range records {
			if len(keep) >= retained {
				break
			}
			keep[rec.Tag] = true
		}

		for tag := range cat.Releases {
			if !keep[tag] && ValidateTag(tag) == nil {
				toDelete = append(toDelete, tag)
			}
		}
		if len(toDelete) == 0 {
			return nil
		}
		sort.Strings(toDelete)

		// CAS-remove expired tags from catalog FIRST.
		for _, tag := range toDelete {
			delete(cat.Releases, tag)
		}
		if _, err := s.writeCatalogCAS(ctx, cat, updatedBy, rev); err != nil {
			toDelete = nil
			return err
		}

		// Only after CAS commit succeeds, delete unreferenced storage prefixes.
		if st, err := s.requireStorage(); err == nil {
			for _, tag := range toDelete {
				prefix, err := StorageTagPrefix(tag)
				if err != nil {
					continue
				}
				if delErr := st.DeletePrefix(ctx, prefix); delErr != nil && !errors.Is(delErr, storage.ErrNotFound) {
					s.log().Warn("Failed to delete expired CLI release prefix", "tag", tag, "error", RedactErrorString(delErr.Error()))
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	actor := updatedBy
	if actor == "" {
		actor = "system:retention-gc"
	}
	now := s.now()
	for _, tag := range toDelete {
		s.invalidateHostingCache()

		s.audit(ctx, &AuditEvent{
			Kind:      AuditKindReleaseDeleted,
			Actor:     actor,
			ActorID:   updatedBy,
			Tag:       tag,
			Timestamp: now,
		})
	}
	return nil
}

// ReconcileStartupMirror is the singleton scheduler job handler
// ("cli-release-mirror"). When hub.cli_releases is enabled and hosting +
// auto_mirror are enabled, it ensures the Hub's running release tag is mirrored
// in the catalog (skipping dev builds and already-present releases).
func (s *Service) ReconcileStartupMirror(ctx context.Context) {
	if s.deps == nil || !s.deps.ExperimentEnabled(experiments.HubCLIReleases) {
		return
	}
	cfg, _, err := s.GetConfig(ctx)
	if err != nil {
		s.log().Warn("CLI release mirror job: failed to read config", "error", RedactErrorString(err.Error()))
		return
	}
	if !cfg.Enabled || !cfg.AutoMirror {
		return
	}
	tag := s.hubVersion()
	if err := ValidateTag(tag); err != nil {
		// Dev or non-release build: skip silently.
		return
	}
	cat, _, err := s.GetCatalog(ctx)
	if err != nil {
		s.log().Warn("CLI release mirror job: failed to read catalog", "error", RedactErrorString(err.Error()))
		return
	}
	if _, exists := cat.Releases[tag]; exists {
		return
	}
	if _, err := s.MirrorRelease(ctx, tag, "system:cli-release-mirror", "system:cli-release-mirror"); err != nil {
		if errors.Is(err, ErrAdminUploadProtected) || errors.Is(err, ErrConflict) {
			return
		}
		s.log().Warn("CLI release mirror job failed", "tag", tag, "error", RedactErrorString(err.Error()))
	}
}

// MirrorAfterHubUpdate is invoked best-effort when Hub BinaryUpdateExecutor
// activates targetTag before restart. It never fails the Hub update itself;
// startup reconciliation on the restarted Hub will retry if needed.
func (s *Service) MirrorAfterHubUpdate(ctx context.Context, targetTag string) {
	if s.deps == nil || !s.deps.ExperimentEnabled(experiments.HubCLIReleases) {
		return
	}
	if ValidateTag(targetTag) != nil {
		return
	}
	cfg, _, err := s.GetConfig(ctx)
	if err != nil || !cfg.Enabled || !cfg.AutoMirror {
		return
	}
	cat, _, err := s.GetCatalog(ctx)
	if err != nil {
		return
	}
	if _, exists := cat.Releases[targetTag]; exists {
		return
	}
	if _, err := s.MirrorRelease(ctx, targetTag, "system:hub-binary-update", "system:hub-binary-update"); err != nil {
		if !errors.Is(err, ErrAdminUploadProtected) && !errors.Is(err, ErrConflict) {
			s.log().Warn("Post-Hub-update CLI release mirror failed (will retry on startup)",
				"tag", targetTag, "error", RedactErrorString(err.Error()))
		}
	}
}

func formatChecksums(assets map[string]AssetRecord) []byte {
	type line struct {
		filename string
		sha256   string
	}
	lines := make([]line, 0, len(assets))
	for _, a := range assets {
		if a.Filename == "" || a.SHA256 == "" {
			continue
		}
		lines = append(lines, line{filename: a.Filename, sha256: strings.ToLower(a.SHA256)})
	}
	sort.Slice(lines, func(i, j int) bool {
		return lines[i].filename < lines[j].filename
	})
	var buf bytes.Buffer
	for _, l := range lines {
		fmt.Fprintf(&buf, "%s  %s\n", l.sha256, l.filename)
	}
	return buf.Bytes()
}

func (s *Service) hardenedDownloadClient() *http.Client {
	c := &http.Client{Timeout: defaultDownloadTimeout}
	if s.deps != nil && s.deps.DownloadClient() != nil {
		*c = *s.deps.DownloadClient()
	}
	c.CheckRedirect = checkReleaseDownloadRedirect
	return c
}

func isAllowedGitHubDownloadHost(host string) bool {
	host = strings.ToLower(host)
	return host == "githubusercontent.com" || strings.HasSuffix(host, ".githubusercontent.com")
}

func isASCIIHostnameWithoutPercent(host string) bool {
	if host == "" {
		return false
	}
	for i := 0; i < len(host); i++ {
		b := host[i]
		if b >= 0x80 || b == '%' {
			return false
		}
	}
	return true
}

func checkReleaseDownloadRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maintenance.MaxReleaseRedirects {
		return fmt.Errorf("too many redirects (more than %d)", maintenance.MaxReleaseRedirects)
	}
	if req.URL.User != nil {
		return fmt.Errorf("refusing redirect to %s (userinfo is not allowed)", RedactURL(req.URL.String()))
	}
	host := req.URL.Hostname()
	if !isASCIIHostnameWithoutPercent(host) {
		return fmt.Errorf("refusing redirect to %s (non-ASCII or percent-encoded host is not allowed)", RedactURL(req.URL.String()))
	}
	if req.URL.Scheme != "https" || !isAllowedGitHubDownloadHost(host) {
		return fmt.Errorf("refusing redirect to %s (only https://*.githubusercontent.com is allowed)", RedactURL(req.URL.String()))
	}
	// Strip sensitive headers on redirect.
	req.Header.Del("Authorization")
	req.Header.Del("Proxy-Authorization")
	req.Header.Del("Referer")
	req.Header.Del("Cookie")
	for k := range req.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-scion-") {
			req.Header.Del(k)
		}
	}
	return nil
}

func fetchCappedNoAuth(ctx context.Context, client *http.Client, rawURL string, maxBytes int64, w io.Writer) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, fmt.Errorf("create download request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("download %s: %s", RedactURL(rawURL), RedactErrorString(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("download %s: HTTP %s", RedactURL(rawURL), resp.Status)
	}
	if resp.ContentLength > maxBytes {
		return 0, fmt.Errorf("%w: %s is %d bytes (limit %d)", maintenance.ErrDownloadTooLarge, RedactURL(rawURL), resp.ContentLength, maxBytes)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return n, fmt.Errorf("download %s: %s", RedactURL(rawURL), RedactErrorString(err.Error()))
	}
	if n > maxBytes {
		return n, fmt.Errorf("%w: %s exceeds %d bytes", maintenance.ErrDownloadTooLarge, RedactURL(rawURL), maxBytes)
	}
	return n, nil
}
