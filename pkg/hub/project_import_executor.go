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
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// executeProjectImport creates the imported project and its bundled resources
// in a rollback-protected sequence mirroring handleProjectClone.
//
// On any failure before committed is set, the deferred LIFO rollback stack
// cleans up created templates, blobs, role bindings, and the project row using
// context.WithoutCancel so client disconnects do not leave orphaned state.
func (s *Server) executeProjectImport(
	ctx context.Context,
	w http.ResponseWriter,
	callerID string,
	bundle *projectbundle.Bundle,
	plan *projecttransfer.ImportPlan,
	req projecttransfer.ImportRequest,
) {
	// ── Step 1: Resolve project name and slug ────────────────────────────
	baseSlug := strings.TrimSpace(req.Slug)
	explicitSlug := baseSlug != ""
	if !explicitSlug {
		baseSlug = api.Slugify(plan.Name)
	} else if isReservedProjectSlug(baseSlug) {
		ValidationError(w, reservedProjectSlugMessage, map[string]interface{}{"field": "slug"})
		return
	} else if !requireProjectSlugFormat(w, baseSlug) {
		return
	}

	slug, err := s.nextAvailableUnreservedSlug(ctx, baseSlug)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if explicitSlug && slug != baseSlug {
		Conflict(w, "A project with slug \""+baseSlug+"\" already exists")
		return
	}

	displayName := plan.Name
	if slug != baseSlug {
		displayName = api.DisplayNameWithSerial(plan.Name, slug, baseSlug)
	}

	project := &store.Project{
		ID:        api.NewUUID(),
		Name:      displayName,
		Slug:      slug,
		CreatedBy: callerID,
		OwnerID:   callerID,
		Labels: map[string]string{
			store.LabelProjectOrigin: store.ProjectOriginHub,
		},
	}
	s.applyNewProjectDefaults(project)

	// ── Rollback stack (LIFO, context.WithoutCancel) ─────────────────────
	var rollback []func()
	committed := false
	defer func() {
		if !committed {
			for i := len(rollback) - 1; i >= 0; i-- {
				rollback[i]()
			}
		}
	}()

	// The caller becomes the imported project's owner: the request credential
	// must cover the owner role before anything is written (matching clone).
	if !s.authorizeProjectOwnerGrant(w, ctx) {
		return
	}

	// Quota enforcement: check and reserve max_projects_per_user before
	// writing anything; released automatically on any rollback.
	releaseQuota, ok := s.reserveProjectCreateQuota(ctx, w, callerID, project.ID)
	if !ok {
		return
	}
	rollback = append(rollback, releaseQuota)

	// ── Step 2: Create project row and owner role binding ────────────────
	if err := s.createProjectWithOwner(ctx, project, callerID); err != nil {
		if errors.Is(err, errProjectOwnerBinding) {
			slog.Error("project import: failed to create owner role binding",
				"project_id", project.ID, "user_id", callerID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to create owner role binding: "+err.Error(), nil)
			return
		}
		if writeFixtureRootError(w, err) {
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	rollback = append(rollback, func() {
		rbCtx := context.WithoutCancel(ctx)
		if _, rbErr := s.store.DeleteRoleBindingsForScope(rbCtx, store.RoleScopeProject, project.ID); rbErr != nil {
			slog.Warn("project import rollback: failed to delete role bindings",
				"project_id", project.ID, "error", rbErr)
		}
		if delErr := s.store.DeleteProject(rbCtx, project.ID); delErr != nil {
			slog.Warn("project import rollback: failed to delete project",
				"project_id", project.ID, "error", delErr)
		}
	})

	// ── Step 3: Create project groups ────────────────────────────────────
	s.createProjectGroup(ctx, project)
	s.createProjectMembersGroup(ctx, project)
	rollback = append(rollback, func() {
		rbCtx := context.WithoutCancel(ctx)
		for {
			groups, listErr := s.store.ListGroups(rbCtx, store.GroupFilter{ProjectID: project.ID}, store.ListOptions{Limit: 100})
			if listErr != nil {
				slog.Warn("project import rollback: failed to list project groups",
					"project_id", project.ID, "error", listErr)
				return
			}
			if len(groups.Items) == 0 {
				return
			}
			deletedAny := false
			for _, g := range groups.Items {
				if delErr := s.store.DeleteGroup(rbCtx, g.ID); delErr != nil {
					slog.Warn("project import rollback: failed to delete project group",
						"project_id", project.ID, "group_id", g.ID, "error", delErr)
					continue
				}
				deletedAny = true
			}
			if !deletedAny || len(groups.Items) < 100 {
				return
			}
		}
	})

	// ── Step 4: Import project-scoped templates ──────────────────────────
	if err := s.importProjectTemplates(ctx, bundle, plan.Templates, project, callerID, &rollback); err != nil {
		slog.Error("project import: template import failed",
			"project_id", project.ID, "error", err)
		if isTemplateCommitRefusal(err) {
			writeTemplateCommitError(w, err)
			return
		}
		if errors.Is(err, errGlobalNameReserved) {
			Conflict(w, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to import templates: "+err.Error(), nil)
		return
	}

	// ── Step 5: Workspace init (best-effort except unavailable storage) ──
	if err := s.initHubManagedProject(ctx, project); err != nil {
		if writeWorkspaceStorageUnavailable(w, err) {
			slog.Error("project import: workspace storage did not respond, rolling back",
				"project_id", project.ID, "error", err)
			return
		}
		slog.Warn("project import: failed to initialize hub-managed workspace",
			"project_id", project.ID, "error", err)
	}

	// ── Step 6: Best-effort post-commit steps ────────────────────────────
	s.ensureProjectGeneralTopic(ctx, project)
	s.events.PublishProjectCreated(ctx, project)

	committed = true

	writeJSON(w, http.StatusCreated, ProjectImportResponse{
		Project:  project,
		Digest:   bundle.Digest,
		Warnings: plan.Warnings,
	})
}

func (s *Server) importProjectTemplates(
	ctx context.Context,
	bundle *projectbundle.Bundle,
	planned []projecttransfer.PlannedTemplate,
	project *store.Project,
	callerID string,
	rollback *[]func(),
) error {
	if len(planned) == 0 {
		return nil
	}

	stor := s.GetStorage()
	if stor == nil {
		return errTemplateStorageNotConfigured
	}

	// Register scope-wide idempotent rollback before creating any template.
	*rollback = append(*rollback, func() {
		rbCtx := context.WithoutCancel(ctx)
		if st := s.GetStorage(); st != nil {
			prefix := storage.TemplateStoragePath(s.HubID(), store.TemplateScopeProject, project.ID, "")
			_ = st.DeletePrefix(rbCtx, storage.DirPrefix(prefix))
		}
		if _, err := s.store.DeleteTemplatesByScope(rbCtx, store.TemplateScopeProject, project.ID); err != nil {
			slog.Warn("project import rollback: failed to delete templates",
				"project_id", project.ID, "error", err)
		}
	})

	for _, pt := range planned {
		name := pt.Entry.Name
		if name == "" {
			name = pt.Entry.Slug
		}
		if !s.workstation {
			if err := s.checkTemplateNotGlobal(ctx, store.TemplateScopeProject, name, pt.Entry.Slug); err != nil {
				return err
			}
		}

		newTmpl := &store.Template{
			ID:          api.NewUUID(),
			Name:        name,
			Slug:        pt.Entry.Slug,
			DisplayName: pt.Entry.DisplayName,
			Description: pt.Entry.Description,
			Scope:       store.TemplateScopeProject,
			ScopeID:     project.ID,
			Status:      store.TemplateStatusActive,
			CreatedBy:   callerID,
			Layout:      store.TemplateLayoutBlobs,
		}
		storagePath := s.templateBlobStoragePath(newTmpl)
		newTmpl.StoragePath = storagePath
		newTmpl.StorageBucket = stor.Bucket()
		newTmpl.StorageURI = storage.StorageURIForPath(stor.Bucket(), storagePath)

		prefix := pt.Entry.Path + "/"
		nextFiles := make([]store.TemplateFile, 0, len(pt.Files))
		written := make(map[string]bool, len(pt.Files))

		for _, fe := range pt.Files {
			data, err := bundle.ReadFile(fe.Path)
			if err != nil {
				_ = stor.DeletePrefix(ctx, templateBlobPrefix(storagePath))
				return fmt.Errorf("read bundle file %q: %w", fe.Path, err)
			}
			blobPath := templateBlobPath(storagePath, fe.SHA256)
			if !written[blobPath] {
				if _, err := stor.Upload(ctx, blobPath, bytes.NewReader(data), storage.UploadOptions{
					ContentType: "application/octet-stream",
				}); err != nil {
					_ = stor.DeletePrefix(ctx, templateBlobPrefix(storagePath))
					return fmt.Errorf("upload template %q blob %q: %w", pt.Entry.Slug, fe.Path, err)
				}
				written[blobPath] = true
			}
			nextFiles = append(nextFiles, store.TemplateFile{
				Path: strings.TrimPrefix(fe.Path, prefix),
				Size: fe.Size,
				Hash: "sha256:" + fe.SHA256,
				Mode: fe.Mode,
			})
		}

		if err := s.commitTemplateFiles(ctx, newTmpl, nextFiles, commitOpts{
			create:  true,
			written: written,
		}); err != nil {
			_ = stor.DeletePrefix(ctx, templateBlobPrefix(storagePath))
			return err
		}
	}

	return nil
}
