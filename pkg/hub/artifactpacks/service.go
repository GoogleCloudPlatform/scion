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

// Package artifactpacks implements the Hub service and HTTP handlers for
// dual-scope (Hub-wide and project-private) HTML artifact build-pack catalogs.
package artifactpacks

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	packfmt "github.com/GoogleCloudPlatform/scion/pkg/artifactpacks"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// HeaderPackDigest carries the expected canonical SHA-256 digest on install.
	HeaderPackDigest = "X-Scion-Pack-Digest"

	// HeaderPackAcknowledge carries explicit install confirmation ("install").
	HeaderPackAcknowledge = "X-Scion-Pack-Acknowledge"

	// DefaultListLimit is the default page size for consumer pack listing.
	DefaultListLimit = 25

	// MaxListLimit is the maximum page size for consumer pack listing.
	MaxListLimit = 100
)

// ErrInvalidCursor indicates a malformed or mismatched pagination cursor.
var ErrInvalidCursor = errors.New("invalid pagination cursor")

// ErrInvalidFilter indicates an unsupported scope or kind filter.
var ErrInvalidFilter = errors.New("invalid filter parameter")

// PackSummary is the admin inventory representation of an installed pack version.
type PackSummary struct {
	Scope       string     `json:"scope"`
	ProjectID   string     `json:"projectId,omitempty"`
	ID          string     `json:"id"`
	Version     string     `json:"version"`
	Title       string     `json:"title"`
	Kind        string     `json:"kind"`
	Entry       string     `json:"entry"`
	Digest      string     `json:"digest"`
	InstalledBy string     `json:"installedBy,omitempty"`
	InstalledAt time.Time  `json:"installedAt"`
	RetiredAt   *time.Time `json:"retiredAt,omitempty"`
}

// ConsumerPackSummary is the public consumer representation of an active pack.
// Installer identity is intentionally omitted from consumer responses.
type ConsumerPackSummary struct {
	Scope     string `json:"scope"`
	ProjectID string `json:"projectId,omitempty"`
	ID        string `json:"id"`
	Version   string `json:"version"`
	Title     string `json:"title"`
	Kind      string `json:"kind"`
	Entry     string `json:"entry"`
	Digest    string `json:"digest"`
}

// ValidateResponse is returned by POST .../validate.
type ValidateResponse struct {
	Valid           bool                      `json:"valid"`
	Scope           string                    `json:"scope"`
	ProjectID       string                    `json:"projectId,omitempty"`
	Descriptor      *packfmt.Manifest         `json:"descriptor,omitempty"`
	Digest          string                    `json:"digest,omitempty"`
	Files           []packfmt.FileEntry       `json:"files,omitempty"`
	HasScripts      bool                      `json:"hasScripts"`
	ScriptFiles     []string                  `json:"scriptFiles,omitempty"`
	OfficialHelper  bool                      `json:"officialHelper"`
	Warnings        []packfmt.ValidationIssue `json:"warnings,omitempty"`
	CollisionStatus string                    `json:"collisionStatus,omitempty"` // none | identical | conflict | retired
	ExistingDigest  string                    `json:"existingDigest,omitempty"`
	Errors          []packfmt.ValidationIssue `json:"errors,omitempty"`
}

// InstallResponse is returned by POST .../install.
type InstallResponse struct {
	Pack       PackSummary `json:"pack"`
	Idempotent bool        `json:"idempotent"`
}

// ConsumerListResponse is returned by GET /api/v1/projects/{projectId}/artifact-build-packs.
type ConsumerListResponse struct {
	Packs      []ConsumerPackSummary `json:"packs"`
	NextCursor string                `json:"nextCursor,omitempty"`
}

// DownloadResult carries the archive bytes and metadata for export or source download.
type DownloadResult struct {
	PackID       string
	Version      string
	Digest       string
	Filename     string
	ArchiveBytes []byte
}

// Service manages Hub-wide and project-private artifact build-pack catalogs.
type Service struct {
	store store.ArtifactBuildPackStore
}

// NewService constructs a build-pack catalog Service.
func NewService(st store.ArtifactBuildPackStore) *Service {
	return &Service{store: st}
}

func scopeFromKey(scopeKey string) (scope, projectID string) {
	if scopeKey == store.ArtifactBuildPackScopeHub {
		return "hub", ""
	}
	return "project", strings.TrimPrefix(scopeKey, store.ArtifactBuildPackScopeProjectPrefix)
}

func toPackSummary(row *store.ArtifactBuildPackVersion) PackSummary {
	return PackSummary{
		Scope:       row.Scope,
		ProjectID:   row.ProjectID,
		ID:          row.PackID,
		Version:     row.Version,
		Title:       row.Title,
		Kind:        row.Kind,
		Entry:       row.Entry,
		Digest:      row.Digest,
		InstalledBy: row.InstalledBy,
		InstalledAt: row.InstalledAt,
		RetiredAt:   row.RetiredAt,
	}
}

func toConsumerSummary(row *store.ArtifactBuildPackVersion) ConsumerPackSummary {
	return ConsumerPackSummary{
		Scope:     row.Scope,
		ProjectID: row.ProjectID,
		ID:        row.PackID,
		Version:   row.Version,
		Title:     row.Title,
		Kind:      row.Kind,
		Entry:     row.Entry,
		Digest:    row.Digest,
	}
}

func sortAdminSummaries(items []PackSummary) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].ID != items[j].ID {
			return items[i].ID < items[j].ID
		}
		if c := packfmt.CompareVersions(items[i].Version, items[j].Version); c != 0 {
			return c > 0 // numeric version descending
		}
		return items[i].Digest < items[j].Digest
	})
}

func sortConsumerSummaries(items []ConsumerPackSummary) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Scope != items[j].Scope {
			return items[i].Scope == "hub" // Hub first, then project
		}
		if items[i].ID != items[j].ID {
			return items[i].ID < items[j].ID
		}
		return packfmt.CompareVersions(items[i].Version, items[j].Version) > 0
	})
}

// ListAdmin returns all installed versions (including retired) in one scope.
func (s *Service) ListAdmin(ctx context.Context, scopeKey string) ([]PackSummary, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("artifact build pack store unavailable")
	}
	rows, err := s.store.ListArtifactBuildPacks(ctx, scopeKey, true)
	if err != nil {
		return nil, err
	}
	out := make([]PackSummary, 0, len(rows))
	for _, r := range rows {
		out = append(out, toPackSummary(r))
	}
	sortAdminSummaries(out)
	return out, nil
}

// ValidateUpload validates a raw .scion-build-pack.tgz upload without writing
// to persistence, reporting descriptor, digest, ordered files, script/helper
// warnings, and collision status against the target scope.
func (s *Service) ValidateUpload(ctx context.Context, scopeKey, actorID string, raw []byte) (*ValidateResponse, int, error) {
	if s == nil || s.store == nil {
		return nil, http.StatusInternalServerError, errors.New("artifact build pack store unavailable")
	}
	scope, projectID := scopeFromKey(scopeKey)
	parsed, err := packfmt.ReadArchive(raw)
	if err != nil {
		if errors.Is(err, packfmt.ErrTooLarge) {
			auditPackOp(ctx, actorID, "validate", scope, projectID, "", "", "", "too_large")
			return &ValidateResponse{
				Valid:     false,
				Scope:     scope,
				ProjectID: projectID,
				Errors: []packfmt.ValidationIssue{{
					Path: "$", Code: "payload_too_large", Message: err.Error(),
				}},
			}, http.StatusRequestEntityTooLarge, nil
		}
		var verr *packfmt.ValidationError
		issues := []packfmt.ValidationIssue{{Path: "$", Code: "invalid_pack", Message: err.Error()}}
		if errors.As(err, &verr) && len(verr.Issues) > 0 {
			issues = verr.Issues
		}
		auditPackOp(ctx, actorID, "validate", scope, projectID, "", "", "", "invalid")
		return &ValidateResponse{
			Valid:     false,
			Scope:     scope,
			ProjectID: projectID,
			Errors:    issues,
		}, http.StatusUnprocessableEntity, nil
	}

	collisionStatus := "none"
	existingDigest := ""
	existing, err := s.store.GetArtifactBuildPackMeta(ctx, scopeKey, parsed.Manifest.ID, parsed.Manifest.Version)
	if err == nil && existing != nil {
		existingDigest = existing.Digest
		switch {
		case existing.RetiredAt != nil:
			collisionStatus = "retired"
		case existing.Digest == parsed.Digest:
			collisionStatus = "identical"
		default:
			collisionStatus = "conflict"
		}
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, http.StatusInternalServerError, err
	}

	desc := parsed.Manifest
	auditPackOp(ctx, actorID, "validate", scope, projectID, desc.ID, desc.Version, parsed.Digest, "ok:"+collisionStatus)
	return &ValidateResponse{
		Valid:           true,
		Scope:           scope,
		ProjectID:       projectID,
		Descriptor:      &desc,
		Digest:          parsed.Digest,
		Files:           parsed.OrderedFiles,
		HasScripts:      parsed.HasScripts,
		ScriptFiles:     parsed.ScriptFiles,
		OfficialHelper:  parsed.OfficialHelper,
		Warnings:        parsed.Warnings,
		CollisionStatus: collisionStatus,
		ExistingDigest:  existingDigest,
	}, http.StatusOK, nil
}

// InstallUpload revalidates the archive bytes, verifies expectedDigest and
// explicit acknowledgment, serializes the canonical archive, and atomically
// installs it into the target scope.
func (s *Service) InstallUpload(ctx context.Context, scopeKey, projectID, actorID, expectedDigest, ackHeader string, raw []byte) (*InstallResponse, *ValidateResponse, int, error) {
	if s == nil || s.store == nil {
		return nil, nil, http.StatusInternalServerError, errors.New("artifact build pack store unavailable")
	}
	scope, _ := scopeFromKey(scopeKey)
	if strings.TrimSpace(ackHeader) != "install" {
		auditPackOp(ctx, actorID, "install", scope, projectID, "", "", "", "missing_acknowledgment")
		return nil, &ValidateResponse{
			Valid:     false,
			Scope:     scope,
			ProjectID: projectID,
			Errors: []packfmt.ValidationIssue{{
				Path:    "$",
				Code:    "install_acknowledgment_required",
				Message: fmt.Sprintf("header %s: install is required", HeaderPackAcknowledge),
			}},
		}, http.StatusUnprocessableEntity, nil
	}
	expectedDigest = strings.ToLower(strings.TrimSpace(expectedDigest))
	if len(expectedDigest) != 64 {
		auditPackOp(ctx, actorID, "install", scope, projectID, "", "", "", "missing_digest")
		return nil, &ValidateResponse{
			Valid:     false,
			Scope:     scope,
			ProjectID: projectID,
			Errors: []packfmt.ValidationIssue{{
				Path:    "$",
				Code:    "expected_digest_required",
				Message: fmt.Sprintf("header %s must contain the 64-character lowercase SHA-256 digest from validate", HeaderPackDigest),
			}},
		}, http.StatusUnprocessableEntity, nil
	}

	parsed, err := packfmt.ReadArchive(raw)
	if err != nil {
		if errors.Is(err, packfmt.ErrTooLarge) {
			auditPackOp(ctx, actorID, "install", scope, projectID, "", "", "", "too_large")
			return nil, &ValidateResponse{
				Valid:     false,
				Scope:     scope,
				ProjectID: projectID,
				Errors:    []packfmt.ValidationIssue{{Path: "$", Code: "payload_too_large", Message: err.Error()}},
			}, http.StatusRequestEntityTooLarge, nil
		}
		var verr *packfmt.ValidationError
		issues := []packfmt.ValidationIssue{{Path: "$", Code: "invalid_pack", Message: err.Error()}}
		if errors.As(err, &verr) && len(verr.Issues) > 0 {
			issues = verr.Issues
		}
		auditPackOp(ctx, actorID, "install", scope, projectID, "", "", "", "invalid")
		return nil, &ValidateResponse{
			Valid:     false,
			Scope:     scope,
			ProjectID: projectID,
			Errors:    issues,
		}, http.StatusUnprocessableEntity, nil
	}

	if parsed.Digest != expectedDigest {
		auditPackOp(ctx, actorID, "install", scope, projectID, parsed.Manifest.ID, parsed.Manifest.Version, parsed.Digest, "digest_mismatch")
		return nil, &ValidateResponse{
			Valid:     false,
			Scope:     scope,
			ProjectID: projectID,
			Digest:    parsed.Digest,
			Errors: []packfmt.ValidationIssue{{
				Path:    "$",
				Code:    "digest_mismatch",
				Message: fmt.Sprintf("uploaded archive digest %s does not match %s %s; re-validate before installing", parsed.Digest, HeaderPackDigest, expectedDigest),
			}},
		}, http.StatusUnprocessableEntity, nil
	}

	canonicalArchive, err := packfmt.ExportArchive(parsed)
	if err != nil {
		if errors.Is(err, packfmt.ErrTooLarge) {
			auditPackOp(ctx, actorID, "install", scope, projectID, parsed.Manifest.ID, parsed.Manifest.Version, parsed.Digest, "canonical_too_large")
			return nil, &ValidateResponse{
				Valid:     false,
				Scope:     scope,
				ProjectID: projectID,
				Errors:    []packfmt.ValidationIssue{{Path: "$", Code: "payload_too_large", Message: err.Error()}},
			}, http.StatusRequestEntityTooLarge, nil
		}
		return nil, nil, http.StatusInternalServerError, err
	}

	record := &store.ArtifactBuildPackVersion{
		ScopeKey:            scopeKey,
		Scope:               scope,
		ProjectID:           projectID,
		PackID:              parsed.Manifest.ID,
		Version:             parsed.Manifest.Version,
		Title:               parsed.Manifest.Title,
		Kind:                string(parsed.Manifest.Kind),
		Entry:               parsed.Manifest.Entry,
		Digest:              parsed.Digest,
		CanonicalDescriptor: string(parsed.CanonicalManifest),
		ArchiveBytes:        canonicalArchive,
		InstalledBy:         actorID,
	}

	created, result, err := s.store.InstallArtifactBuildPack(ctx, record)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrArtifactBuildPackVersionRetired):
			auditPackOp(ctx, actorID, "install", scope, projectID, parsed.Manifest.ID, parsed.Manifest.Version, parsed.Digest, "version_retired")
			return nil, nil, http.StatusConflict, err
		case errors.Is(err, store.ErrArtifactBuildPackVersionConflict):
			auditPackOp(ctx, actorID, "install", scope, projectID, parsed.Manifest.ID, parsed.Manifest.Version, parsed.Digest, "version_conflict")
			return nil, nil, http.StatusConflict, err
		case errors.Is(err, store.ErrNotFound):
			auditPackOp(ctx, actorID, "install", scope, projectID, parsed.Manifest.ID, parsed.Manifest.Version, parsed.Digest, "project_not_found")
			return nil, nil, http.StatusNotFound, err
		default:
			return nil, nil, http.StatusInternalServerError, err
		}
	}

	outcome := "created"
	status := http.StatusCreated
	if !created {
		outcome = "identical"
		status = http.StatusOK
	}
	auditPackOp(ctx, actorID, "install", scope, projectID, result.PackID, result.Version, result.Digest, outcome)
	return &InstallResponse{
		Pack:       toPackSummary(result),
		Idempotent: !created,
	}, nil, status, nil
}

// Retire idempotently retires an installed build-pack version matching ifMatch.
func (s *Service) Retire(ctx context.Context, scopeKey, actorID, packID, version, ifMatch string) (*PackSummary, int, error) {
	if s == nil || s.store == nil {
		return nil, http.StatusInternalServerError, errors.New("artifact build pack store unavailable")
	}
	scope, projectID := scopeFromKey(scopeKey)
	expectedDigest := parseIfMatchDigest(ifMatch)
	if expectedDigest == "" {
		auditPackOp(ctx, actorID, "retire", scope, projectID, packID, version, "", "missing_if_match")
		return nil, http.StatusPreconditionFailed, store.ErrArtifactBuildPackPreconditionFailed
	}

	row, err := s.store.RetireArtifactBuildPack(ctx, scopeKey, packID, version, expectedDigest)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			auditPackOp(ctx, actorID, "retire", scope, projectID, packID, version, expectedDigest, "not_found")
			return nil, http.StatusNotFound, err
		case errors.Is(err, store.ErrArtifactBuildPackPreconditionFailed):
			auditPackOp(ctx, actorID, "retire", scope, projectID, packID, version, expectedDigest, "precondition_failed")
			return nil, http.StatusPreconditionFailed, err
		default:
			return nil, http.StatusInternalServerError, err
		}
	}

	auditPackOp(ctx, actorID, "retire", scope, projectID, row.PackID, row.Version, row.Digest, "retired")
	summary := toPackSummary(row)
	return &summary, http.StatusOK, nil
}

// ExportAdmin returns archive bytes for an installed version (even when retired).
func (s *Service) ExportAdmin(ctx context.Context, scopeKey, actorID, packID, version string) (*DownloadResult, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("artifact build pack store unavailable")
	}
	scope, projectID := scopeFromKey(scopeKey)
	row, err := s.store.GetArtifactBuildPackDownload(ctx, scopeKey, packID, version, false)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			auditPackOp(ctx, actorID, "export", scope, projectID, packID, version, "", "not_found")
		}
		return nil, err
	}
	auditPackOp(ctx, actorID, "export", scope, projectID, row.PackID, row.Version, row.Digest, "ok")
	return &DownloadResult{
		PackID:       row.PackID,
		Version:      row.Version,
		Digest:       row.Digest,
		Filename:     fmt.Sprintf("%s-%s%s", row.PackID, row.Version, packfmt.ArchiveSuffix),
		ArchiveBytes: row.ArchiveBytes,
	}, nil
}

type consumerCursor struct {
	ProjectID   string `json:"p"`
	ScopeFilter string `json:"sf,omitempty"`
	KindFilter  string `json:"kf,omitempty"`
	LastScope   string `json:"sc"`
	LastID      string `json:"id"`
	LastVersion string `json:"v"`
}

// ListConsumer returns active Hub and current-project build packs sorted
// Hub-first then project, within each by ID ascending then numeric version
// descending, with cursor pagination bound to projectID and filters.
func (s *Service) ListConsumer(ctx context.Context, projectID, scopeFilter, kindFilter, cursor string, limit int) (*ConsumerListResponse, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("artifact build pack store unavailable")
	}
	if scopeFilter != "" && scopeFilter != "hub" && scopeFilter != "project" {
		return nil, fmt.Errorf("%w: scope must be hub or project", ErrInvalidFilter)
	}
	if kindFilter != "" && !packfmt.Kind(kindFilter).Valid() {
		return nil, fmt.Errorf("%w: kind must be html, review, or app", ErrInvalidFilter)
	}
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}

	var after *consumerCursor
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil {
			return nil, ErrInvalidCursor
		}
		var c consumerCursor
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, ErrInvalidCursor
		}
		if c.ProjectID != projectID || c.ScopeFilter != scopeFilter || c.KindFilter != kindFilter ||
			c.LastScope == "" || c.LastID == "" || c.LastVersion == "" {
			return nil, ErrInvalidCursor
		}
		after = &c
	}

	rows, err := s.store.ListActiveArtifactBuildPacksForProject(ctx, projectID)
	if err != nil {
		return nil, err
	}

	items := make([]ConsumerPackSummary, 0, len(rows))
	for _, r := range rows {
		if scopeFilter != "" && r.Scope != scopeFilter {
			continue
		}
		if kindFilter != "" && r.Kind != kindFilter {
			continue
		}
		items = append(items, toConsumerSummary(r))
	}
	sortConsumerSummaries(items)

	// Apply cursor filter after canonical sort.
	startIdx := 0
	if after != nil {
		startIdx = len(items)
		for i, item := range items {
			if isAfterCursor(item, after) {
				startIdx = i
				break
			}
		}
	}
	remaining := items[startIdx:]

	var nextCursor string
	if len(remaining) > limit {
		page := remaining[:limit]
		last := page[len(page)-1]
		c := consumerCursor{
			ProjectID:   projectID,
			ScopeFilter: scopeFilter,
			KindFilter:  kindFilter,
			LastScope:   last.Scope,
			LastID:      last.ID,
			LastVersion: last.Version,
		}
		if raw, err := json.Marshal(c); err == nil {
			nextCursor = base64.RawURLEncoding.EncodeToString(raw)
		}
		remaining = page
	}

	return &ConsumerListResponse{
		Packs:      remaining,
		NextCursor: nextCursor,
	}, nil
}

func isAfterCursor(item ConsumerPackSummary, c *consumerCursor) bool {
	if item.Scope != c.LastScope {
		// Hub comes before project.
		return c.LastScope == "hub" && item.Scope == "project"
	}
	if item.ID != c.LastID {
		return item.ID > c.LastID
	}
	// Version is sorted descending.
	return packfmt.CompareVersions(item.Version, c.LastVersion) < 0
}

// DownloadConsumer returns archive bytes for an active Hub or current-project
// build pack version. Retired or out-of-scope packs return store.ErrNotFound.
func (s *Service) DownloadConsumer(ctx context.Context, projectID, actorID, scope, packID, version string) (*DownloadResult, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("artifact build pack store unavailable")
	}
	var scopeKey string
	switch scope {
	case "hub":
		scopeKey = store.ArtifactBuildPackScopeHub
	case "project":
		var err error
		scopeKey, err = store.ArtifactBuildPackScopeKey(projectID)
		if err != nil {
			return nil, store.ErrNotFound
		}
	default:
		return nil, store.ErrNotFound
	}

	row, err := s.store.GetArtifactBuildPackDownload(ctx, scopeKey, packID, version, true)
	if err != nil {
		return nil, err
	}
	auditPackOp(ctx, actorID, "download_source", scope, projectID, row.PackID, row.Version, row.Digest, "ok")
	return &DownloadResult{
		PackID:       row.PackID,
		Version:      row.Version,
		Digest:       row.Digest,
		Filename:     fmt.Sprintf("%s-%s%s", row.PackID, row.Version, packfmt.ArchiveSuffix),
		ArchiveBytes: row.ArchiveBytes,
	}, nil
}

func parseIfMatchDigest(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "W/") {
		s = strings.TrimSpace(strings.TrimPrefix(s, "W/"))
	}
	s = strings.Trim(s, `"`)
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) != 64 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return ""
		}
	}
	return s
}

func auditPackOp(ctx context.Context, actorID, op, scope, projectID, packID, version, digest, outcome string) {
	slog.InfoContext(ctx, "artifact build pack audit",
		"audit_type", "artifact_build_pack",
		"actor_id", actorID,
		"timestamp", time.Now().UTC().Format(time.RFC3339),
		"operation", op,
		"scope", scope,
		"project_id", projectID,
		"pack_id", packID,
		"version", version,
		"digest", digest,
		"outcome", outcome,
	)
}
