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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/appsnapshot"
	"github.com/GoogleCloudPlatform/scion/pkg/gitref"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/Masterminds/semver/v3"
)

// executeProjectImport creates the imported project and all bundled resources
// in a rollback-protected sequence mirroring handleProjectClone.
//
// On any failure before committed is set, the deferred LIFO rollback stack
// cleans up created hooks, env vars, skill injections, skills, templates,
// harness configs, storage prefixes, groups, role bindings, quota, and the
// project row using context.WithoutCancel so client disconnects do not leave
// orphaned state.
func (s *Server) executeProjectImport(
	ctx context.Context,
	w http.ResponseWriter,
	callerID string,
	bundle *projectbundle.Bundle,
	plan *projecttransfer.ImportPlan,
	req projecttransfer.ImportRequest,
	importedSettings *hubclient.ProjectSettings,
	bundleSource string,
	sourceCommit string,
	appInstall *appInstallOptions,
) {
	// ── Step 1: Resolve project name, slug, labels, workspace & annotations ─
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

	// Encode bundle-requirements annotation before writing anything so an
	// over-limit payload fails cleanly with 422.
	reqAnnotation, err := encodeBundleRequirementsAnnotation(plan)
	if err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}

	labels := make(map[string]string)
	if plan.Project != nil && len(plan.Project.Labels) > 0 {
		for k, v := range filterPortableProjectLabels(plan.Project.Labels, true) {
			labels[k] = v
		}
	}

	var (
		gitRemote  string
		sharedDirs []api.SharedDir
	)
	if plan.Project != nil {
		if len(plan.Project.SharedDirs) > 0 {
			sharedDirs = append([]api.SharedDir(nil), plan.Project.SharedDirs...)
		}
		if ws := plan.Project.Workspace; ws != nil {
			if rawRemote := trimRemote(ws.GitRemote); rawRemote != "" {
				stripped := util.StripGitURLCredentials(rawRemote)
				canonical := dropDefaultPort(stripped)
				gitRemote = util.NormalizeGitRemote(canonical)
				labels[store.LabelCloneURL] = util.ToHTTPSCloneURL(canonical)
				if srcURL := util.SanitizeGitSourceURL(stripped); srcURL != "" {
					labels[store.LabelSourceURL] = srcURL
				}
				defaultBranch := strings.TrimSpace(ws.DefaultBranch)
				if defaultBranch == "" {
					defaultBranch = "main"
				} else if err := gitref.ValidBranch(defaultBranch); err != nil {
					vErr := defaultBranchValidationError(err)
					ValidationError(w, vErr.message, vErr.details)
					return
				}
				labels[store.LabelDefaultBranch] = defaultBranch
				if len(s.config.AllowedCloneHosts) > 0 {
					if err := checkHubProjectRemoteAndCloneURL(labels[store.LabelCloneURL], gitRemote, s.config.AllowedCloneHosts); err != nil {
						if !writeSharedCloneSourceRefused(w, err) {
							InternalError(w)
						}
						return
					}
				}
			}
			storeMode, modeErr := projecttransfer.ManifestWorkspaceModeToStoreLabel(ws.Mode, gitRemote != "")
			if modeErr != nil {
				ValidationError(w, modeErr.Error(), map[string]interface{}{"field": "workspaceMode"})
				return
			}
			resolvedLabels, labelErr := resolveCreateWorkspaceModeLabels(storeMode, labels, gitRemote != "")
			if labelErr != nil {
				ValidationError(w, labelErr.Error(), map[string]interface{}{"field": "workspaceMode"})
				return
			}
			labels = resolvedLabels
		}
	}

	labels[store.LabelProjectOrigin] = store.ProjectOriginHub
	if req.AsTemplate {
		labels[store.LabelTemplate] = "true"
	}

	project := &store.Project{
		ID:         api.NewUUID(),
		Name:       displayName,
		Slug:       slug,
		GitRemote:  gitRemote,
		SharedDirs: sharedDirs,
		CreatedBy:  callerID,
		OwnerID:    callerID,
		Labels:     labels,
	}
	if importedSettings != nil {
		applyProjectSettingsToAnnotations(project, importedSettings)
	}
	// Apply Hub create-time defaults AFTER imported settings so Hub role
	// defaults (DefaultMaxAgentRole / DefaultAgentRole / DefaultInstallationAgentRole)
	// are preserved whenever the bundle did not explicitly specify them (R1).
	s.applyNewProjectDefaults(project)
	if project.Annotations == nil {
		project.Annotations = make(map[string]string)
	}
	project.Annotations[AnnotationBundleName] = bundle.Manifest.Metadata.Name
	if bundle.Manifest.Metadata.Version != "" {
		project.Annotations[AnnotationBundleVersion] = bundle.Manifest.Metadata.Version
	}
	if bundleSource == "" {
		bundleSource = "upload"
	}
	project.Annotations[AnnotationBundleDigest] = bundle.Digest
	project.Annotations[AnnotationBundleSource] = bundleSource
	project.Annotations[AnnotationBundleImportedAt] = time.Now().UTC().Format(time.RFC3339)
	if reqAnnotation != "" {
		project.Annotations[AnnotationBundleRequirements] = reqAnnotation
	}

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

	// Persist the planned application snapshot (blobs, manifest and
	// app_snapshots row) only now that every validation, authorization and
	// quota check has passed. Content-addressed objects are shared between
	// imports, so they are not removed on rollback.
	if appInstall != nil && appInstall.Snapshot != nil {
		snapBundle := bundle
		if appInstall.ReferenceBundle != nil {
			snapBundle = appInstall.ReferenceBundle
		}
		if err := s.appBindingService().PersistSnapshot(ctx, snapBundle, appInstall.Snapshot,
			appInstall.SourceURL, appInstall.SourceCommit); err != nil {
			slog.Error("project import: failed to store application snapshot", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to store application snapshot", nil)
			return
		}
	}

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

	// Reference-exported bundle import (design-app.md §4.9): install the
	// referenced application's rows first (with ManagedBy="app"), then install
	// the user-owned overlay rows from the outer bundle (with ManagedBy="").
	managedBy := ""
	if appInstall != nil && appInstall.ReferenceBundle == nil {
		managedBy = appInstall.ManagedBy
	}

	hookImported := false
	hookScriptSHA256 := ""
	if appInstall != nil && appInstall.ReferenceBundle != nil && appInstall.ReferencePlan != nil {
		refB := appInstall.ReferenceBundle
		refP := appInstall.ReferencePlan
		if err := s.importProjectHarnessConfigs(ctx, refB, refP.HarnessConfigs, project, callerID, store.ManagedByApp, &rollback); err != nil {
			slog.Error("project import: referenced app harness config import failed", "project_id", project.ID, "error", err)
			if errors.Is(err, errGlobalNameReserved) {
				Conflict(w, err.Error())
				return
			}
			writeHarnessConfigCommitError(w, err)
			return
		}
		if err := s.importProjectTemplates(ctx, refB, refP.Templates, project, callerID, store.ManagedByApp, appInstall.ReferenceResolvedTemplates, &rollback); err != nil {
			slog.Error("project import: referenced app template import failed", "project_id", project.ID, "error", err)
			if isTemplateCommitRefusal(err) {
				writeTemplateCommitError(w, err)
				return
			}
			if errors.Is(err, errGlobalNameReserved) {
				Conflict(w, err.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to import referenced app templates: "+err.Error(), nil)
			return
		}
		if err := s.importProjectSkills(ctx, refB, refP.Skills, project, callerID, store.ManagedByApp, &rollback); err != nil {
			slog.Error("project import: referenced app skill import failed", "project_id", project.ID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to import referenced app skills: "+err.Error(), nil)
			return
		}
		if err := s.importProjectSkillInjections(ctx, refP.SkillInjections, project.ID, callerID, store.ManagedByApp, &rollback); err != nil {
			slog.Error("project import: referenced app skill injection import failed", "project_id", project.ID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to import referenced app skill injections: "+err.Error(), nil)
			return
		}
		if err := s.importProjectEnvVars(ctx, refP.EnvVars, project.ID, callerID, store.ManagedByApp, &rollback); err != nil {
			slog.Error("project import: referenced app env var import failed", "project_id", project.ID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to import referenced app environment variables: "+err.Error(), nil)
			return
		}
		if refP.PreStartHook != nil {
			if err := s.importProjectPreStartHook(ctx, refP.PreStartHook, project.ID, callerID, store.ManagedByApp, &rollback); err != nil {
				slog.Error("project import: referenced app pre-start hook import failed", "project_id", project.ID, "error", err)
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to import referenced app pre-start hook: "+err.Error(), nil)
				return
			}
			hookImported = true
			hookScriptSHA256 = refP.PreStartHook.SHA256
		}
	}

	// ── Step 4: Import project-scoped harness configs ────────────────────
	if err := s.importProjectHarnessConfigs(ctx, bundle, plan.HarnessConfigs, project, callerID, managedBy, &rollback); err != nil {
		slog.Error("project import: harness config import failed",
			"project_id", project.ID, "error", err)
		if errors.Is(err, errGlobalNameReserved) {
			Conflict(w, err.Error())
			return
		}
		writeHarnessConfigCommitError(w, err)
		return
	}

	// ── Step 5: Import project-scoped templates ──────────────────────────
	var importResolvedTemplates []appsnapshot.ResolvedTemplate
	if appInstall != nil && appInstall.ReferenceBundle == nil {
		importResolvedTemplates = appInstall.ResolvedTemplates
	}
	if err := s.importProjectTemplates(ctx, bundle, plan.Templates, project, callerID, managedBy, importResolvedTemplates, &rollback); err != nil {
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

	// ── Step 6: Import project-scoped skills and published versions ──────
	if err := s.importProjectSkills(ctx, bundle, plan.Skills, project, callerID, managedBy, &rollback); err != nil {
		slog.Error("project import: skill import failed",
			"project_id", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to import skills: "+err.Error(), nil)
		return
	}

	// ── Step 7: Import skill injections (rebind own-project URIs) ────────
	if err := s.importProjectSkillInjections(ctx, plan.SkillInjections, project.ID, callerID, managedBy, &rollback); err != nil {
		slog.Error("project import: skill injection import failed",
			"project_id", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to import skill injections: "+err.Error(), nil)
		return
	}

	// ── Step 8: Import non-sensitive env vars ────────────────────────────
	if err := s.importProjectEnvVars(ctx, plan.EnvVars, project.ID, callerID, managedBy, &rollback); err != nil {
		slog.Error("project import: env var import failed",
			"project_id", project.ID, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"Failed to import environment variables: "+err.Error(), nil)
		return
	}

	// ── Step 9: Import pre-start hook (active after acknowledgement, S8) ─
	if plan.PreStartHook != nil {
		if err := s.importProjectPreStartHook(ctx, plan.PreStartHook, project.ID, callerID, managedBy, &rollback); err != nil {
			slog.Error("project import: pre-start hook import failed",
				"project_id", project.ID, "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to import pre-start hook: "+err.Error(), nil)
			return
		}
		hookImported = true
		hookScriptSHA256 = plan.PreStartHook.SHA256
	}

	// ── Step 9b: Bind Scion Application (inside the same rollback stack) ─
	var createdBinding *store.ProjectAppBinding
	if appInstall != nil && appInstall.Snapshot != nil {
		sourceKind := appInstall.SourceKind
		if sourceKind == "" {
			sourceKind = store.AppSourceKindSCM
		}
		appManifest := bundle.Manifest
		if appInstall.ReferenceBundle != nil {
			appManifest = appInstall.ReferenceBundle.Manifest
		}
		binding, bindErr := s.appBindingService().BindProject(ctx, &store.ProjectAppBinding{
			ProjectID:      project.ID,
			SourceKind:     sourceKind,
			SourceURL:      appInstall.SourceURL,
			Ref:            appInstall.SourceRef,
			Commit:         appInstall.SourceCommit,
			Digest:         appInstall.Snapshot.Digest,
			Name:           appManifest.Metadata.Name,
			Version:        appManifest.Metadata.Version,
			MountName:      appInstall.MountName,
			PathOnPATH:     appInstall.PathOnPATH,
			DefaultsDigest: projecttransfer.ComputeDefaultsDigest(appManifest),
			ApplyState:     store.AppApplyStateOK,
			UpdatedBy:      callerID,
		})
		if bindErr != nil {
			slog.Error("project import: app binding failed",
				"project_id", project.ID, "error", bindErr)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to record application binding: "+bindErr.Error(), nil)
			return
		}
		createdBinding = binding
		rollback = append(rollback, func() {
			rbCtx := context.WithoutCancel(ctx)
			if delErr := s.store.DeleteProjectAppBinding(rbCtx, project.ID); delErr != nil {
				slog.Warn("project import rollback: failed to delete app binding",
					"project_id", project.ID, "error", delErr)
			}
		})
	}

	// ── Step 10: Auto-associate GitHub App installation before clone ───────
	// Must run before cloneSharedWorkspaceProject so resolveCloneToken can
	// mint a GitHub App installation token for private repositories (mirrors
	// project_clone.go and createProject).
	if project.GitRemote != "" && project.GitHubInstallationID == nil {
		s.autoAssociateGitHubInstallation(ctx, project)
	}

	// ── Step 11: Workspace init (mirrors clone §4.9) ─────────────────────
	if project.IsSharedWorkspace() {
		if err := s.cloneSharedWorkspaceProject(ctx, project); err != nil {
			slog.Error("project import: shared workspace init failed",
				"project_id", project.ID, "error", err)
			if writeSharedCloneSourceRefused(w, err) {
				return
			}
			if writeWorkspaceStorageUnavailable(w, err) {
				return
			}
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to initialize workspace: "+err.Error(), nil)
			return
		}
	} else if project.GitRemote == "" {
		if err := s.initHubManagedProject(ctx, project); err != nil {
			if writeWorkspaceStorageUnavailable(w, err) {
				slog.Error("project import: workspace storage did not respond, rolling back",
					"project_id", project.ID, "error", err)
				return
			}
			slog.Warn("project import: failed to initialize hub-managed workspace",
				"project_id", project.ID, "error", err)
		}
	} else {
		s.ensureSharedProjectIdentityBestEffort(project)
	}

	// ── Step 12: Best-effort post-commit steps (mirrors clone) ───────────
	s.autoLinkClonedProviders(ctx, project)
	if !req.AsTemplate {
		s.ensureProjectGeneralTopic(ctx, project)
	}
	s.events.PublishProjectCreated(ctx, project)

	committed = true

	// Emit structured audit event (design-1174.md §4.5, §4.7 S8).
	auditAttrs := []any{
		"event", "project.import",
		"project_id", project.ID,
		"actor_id", callerID,
		"bundle_digest", bundle.Digest,
		"bundle_source", bundleSource,
		"bundle_name", bundle.Manifest.Metadata.Name,
		"bundle_version", bundle.Manifest.Metadata.Version,
		"as_template", req.AsTemplate,
		"template_count", len(plan.Templates),
		"harness_config_count", len(plan.HarnessConfigs),
		"skill_count", len(plan.Skills),
		"skill_injection_count", len(plan.SkillInjections),
		"env_var_count", countNonSensitiveEnvVars(plan.EnvVars),
		"hook_imported", hookImported,
	}
	if sourceCommit != "" {
		auditAttrs = append(auditAttrs, "source_commit", sourceCommit)
	}
	if hookImported {
		auditAttrs = append(auditAttrs, "hook_script_sha256", hookScriptSHA256)
	}
	slog.InfoContext(ctx, "audit: project.import", auditAttrs...)

	var snapDigest string
	if appInstall != nil && appInstall.Snapshot != nil {
		snapDigest = appInstall.Snapshot.Digest
		slog.InfoContext(ctx, "audit: project.app.install",
			"event", "project.app.install",
			"project_id", project.ID,
			"actor_id", callerID,
			"app_name", bundle.Manifest.Metadata.Name,
			"app_version", bundle.Manifest.Metadata.Version,
			"to_commit", appInstall.SourceCommit,
			"to_digest", snapDigest,
			"hook_changed", hookImported,
			"bin_changed", plan.Application != nil && len(plan.Application.BinFiles) > 0,
		)
	}

	writeJSON(w, http.StatusCreated, ProjectImportResponse{
		Project:        project,
		Digest:         bundle.Digest,
		SnapshotDigest: snapDigest,
		SourceCommit:   sourceCommit,
		AppBinding:     createdBinding,
		Checklist:      plan.Checklist,
		Warnings:       plan.Warnings,
	})
}

func countNonSensitiveEnvVars(vars []projectbundle.EnvVarEntry) int {
	n := 0
	for _, ev := range vars {
		if !ev.Sensitive {
			n++
		}
	}
	return n
}

func (s *Server) importProjectHarnessConfigs(
	ctx context.Context,
	bundle *projectbundle.Bundle,
	planned []projecttransfer.PlannedHarnessConfig,
	project *store.Project,
	callerID string,
	managedBy string,
	rollback *[]func(),
) error {
	if len(planned) == 0 {
		return nil
	}

	stor := s.GetStorage()
	if stor == nil {
		return errHarnessConfigStorageNotConfigured
	}

	// Register scope-wide idempotent rollback before creating any harness config.
	*rollback = append(*rollback, func() {
		rbCtx := context.WithoutCancel(ctx)
		if st := s.GetStorage(); st != nil {
			prefix := storage.HarnessConfigStoragePath(s.HubID(), store.HarnessConfigScopeProject, project.ID, "")
			_ = st.DeletePrefix(rbCtx, storage.DirPrefix(prefix))
		}
		if _, err := s.store.DeleteHarnessConfigsByScope(rbCtx, store.HarnessConfigScopeProject, project.ID); err != nil {
			slog.Warn("project import rollback: failed to delete harness configs",
				"project_id", project.ID, "error", err)
		}
	})

	for _, phc := range planned {
		name := phc.Entry.Name
		if name == "" {
			name = phc.Entry.Slug
		}
		if err := s.checkHarnessConfigNotGlobal(ctx, store.HarnessConfigScopeProject, name, phc.Entry.Slug); err != nil {
			return err
		}

		newHC := &store.HarnessConfig{
			ID:          api.NewUUID(),
			Name:        name,
			Slug:        phc.Entry.Slug,
			DisplayName: phc.Entry.DisplayName,
			Description: phc.Entry.Description,
			Scope:       store.HarnessConfigScopeProject,
			ScopeID:     project.ID,
			Status:      store.HarnessConfigStatusActive,
			CreatedBy:   callerID,
			Layout:      store.HarnessConfigLayoutBlobs,
			ManagedBy:   managedBy,
		}
		if managedBy == store.ManagedByApp && phc.Entry.Slug != "" {
			if orig := phc.Entry.Slug; orig != "" {
				// Record app_slug when renamed at install (OriginalSlug populated by planner when renamed).
				if phc.OriginalSlug != "" {
					newHC.AppSlug = phc.OriginalSlug
				}
			}
		}
		storagePath := s.harnessConfigBlobStoragePath(newHC)
		newHC.StoragePath = storagePath
		newHC.StorageBucket = stor.Bucket()
		newHC.StorageURI = storage.StorageURIForPath(storageProviderOf(stor), stor.Bucket(), storagePath)

		prefix := phc.Entry.Path + "/"
		nextFiles := make([]store.TemplateFile, 0, len(phc.Files))
		written := make(map[string]bool, len(phc.Files))

		for _, fe := range phc.Files {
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
					return fmt.Errorf("upload harness config %q blob %q: %w", phc.Entry.Slug, fe.Path, err)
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

		if err := s.commitHarnessConfigFiles(ctx, newHC, nextFiles, harnessConfigCommitOpts{
			create:  true,
			written: written,
		}); err != nil {
			_ = stor.DeletePrefix(ctx, templateBlobPrefix(storagePath))
			return err
		}
	}

	return nil
}

func (s *Server) importProjectTemplates(
	ctx context.Context,
	bundle *projectbundle.Bundle,
	planned []projecttransfer.PlannedTemplate,
	project *store.Project,
	callerID string,
	managedBy string,
	resolvedTemplates []appsnapshot.ResolvedTemplate,
	rollback *[]func(),
) error {
	if len(planned) == 0 {
		return nil
	}
	resolvedBySlug := resolvedTemplateBySlug(resolvedTemplates)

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
			ManagedBy:   managedBy,
		}
		if managedBy == store.ManagedByApp && pt.OriginalSlug != "" {
			newTmpl.AppSlug = pt.OriginalSlug
		}
		origSlug := pt.OriginalSlug
		if origSlug == "" {
			origSlug = pt.Entry.Slug
		}
		sourceCommit := ""
		if rt, ok := resolvedBySlug[origSlug]; ok {
			newTmpl.SourceURL = rt.URI
			sourceCommit = rt.Commit
		}
		storagePath := s.templateBlobStoragePath(newTmpl)
		newTmpl.StoragePath = storagePath
		newTmpl.StorageBucket = stor.Bucket()
		newTmpl.StorageURI = storage.StorageURIForPath(storageProviderOf(stor), stor.Bucket(), storagePath)

		prefix := pt.Entry.EffectivePath() + "/"
		nextFiles := make([]store.TemplateFile, 0, len(pt.Files))
		written := make(map[string]bool, len(pt.Files))

		for _, fe := range pt.Files {
			var (
				data   []byte
				err    error
				shaHex = fe.SHA256
				size   = fe.Size
			)
			if override, hasOverride := pt.FileOverrides[fe.Path]; hasOverride {
				data = override
				sum := sha256.Sum256(data)
				shaHex = hex.EncodeToString(sum[:])
				size = int64(len(data))
			} else {
				data, err = bundle.ReadFile(fe.Path)
				if err != nil {
					_ = stor.DeletePrefix(ctx, templateBlobPrefix(storagePath))
					return fmt.Errorf("read bundle file %q: %w", fe.Path, err)
				}
			}
			blobPath := templateBlobPath(storagePath, shaHex)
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
				Size: size,
				Hash: "sha256:" + shaHex,
				Mode: fe.Mode,
			})
		}

		if err := s.commitTemplateFiles(ctx, newTmpl, nextFiles, commitOpts{
			create:          true,
			written:         written,
			setSourceCommit: true,
			sourceCommit:    sourceCommit,
		}); err != nil {
			_ = stor.DeletePrefix(ctx, templateBlobPrefix(storagePath))
			return err
		}
	}

	return nil
}

func (s *Server) importProjectSkills(
	ctx context.Context,
	bundle *projectbundle.Bundle,
	planned []projecttransfer.PlannedSkill,
	project *store.Project,
	callerID string,
	managedBy string,
	rollback *[]func(),
) error {
	if len(planned) == 0 {
		return nil
	}

	stor := s.GetStorage()
	if stor == nil {
		return errors.New("storage not configured")
	}

	var createdSkillIDs []string
	*rollback = append(*rollback, func() {
		rbCtx := context.WithoutCancel(ctx)
		if st := s.GetStorage(); st != nil {
			prefix := storage.SkillStoragePath(s.HubID(), store.SkillScopeProject, project.ID, "")
			_ = st.DeletePrefix(rbCtx, storage.DirPrefix(prefix))
		}
		for i := len(createdSkillIDs) - 1; i >= 0; i-- {
			if err := s.store.PurgeSkill(rbCtx, createdSkillIDs[i]); err != nil && !errors.Is(err, store.ErrNotFound) {
				slog.Warn("project import rollback: failed to purge skill",
					"project_id", project.ID, "skill_id", createdSkillIDs[i], "error", err)
			}
		}
	})

	for _, ps := range planned {
		name := ps.Entry.Name
		if name == "" {
			name = ps.Entry.Slug
		}
		if err := api.ValidateSkillName(name); err != nil {
			return fmt.Errorf("skill %q has invalid name %q: %w", ps.Entry.Slug, name, err)
		}
		if name != ps.Entry.Slug {
			return fmt.Errorf("skill %q name %q must match slug", ps.Entry.Slug, name)
		}
		storagePath := storage.SkillStoragePath(s.HubID(), store.SkillScopeProject, project.ID, ps.Entry.Slug)
		newSkill := &store.Skill{
			ID:            api.NewUUID(),
			Name:          name,
			Slug:          ps.Entry.Slug,
			Description:   ps.Entry.Description,
			Scope:         store.SkillScopeProject,
			ScopeID:       project.ID,
			Tags:          append([]string(nil), ps.Entry.Tags...),
			OwnerID:       callerID,
			CreatedBy:     callerID,
			UpdatedBy:     callerID,
			StoragePath:   storagePath,
			StorageBucket: stor.Bucket(),
			StorageURI:    storage.StorageURIForPath(storageProviderOf(stor), stor.Bucket(), storagePath),
			ManagedBy:     managedBy,
		}
		if err := s.store.CreateSkill(ctx, newSkill); err != nil {
			return fmt.Errorf("create skill %q: %w", ps.Entry.Slug, err)
		}
		createdSkillIDs = append(createdSkillIDs, newSkill.ID)

		for _, pv := range ps.Versions {
			if _, err := semver.NewVersion(pv.Entry.Version); err != nil {
				return fmt.Errorf("skill %q version %q is not valid semver: %w", ps.Entry.Slug, pv.Entry.Version, err)
			}
			if len(pv.Files) > projectbundle.MaxSkillFilesPerVersion {
				return fmt.Errorf("skill %q version %q has %d files, exceeding limit of %d", ps.Entry.Slug, pv.Entry.Version, len(pv.Files), projectbundle.MaxSkillFilesPerVersion)
			}
			sv := &store.SkillVersion{
				ID:          api.NewUUID(),
				SkillID:     newSkill.ID,
				Version:     pv.Entry.Version,
				Status:      store.SkillVersionStatusDraft,
				PublisherID: callerID,
			}
			if err := s.store.CreateSkillVersion(ctx, sv); err != nil {
				return fmt.Errorf("create skill %q version %q: %w", ps.Entry.Slug, pv.Entry.Version, err)
			}

			prefix := pv.Entry.Path + "/"
			manifest := make([]store.TemplateFile, 0, len(pv.Files))
			for _, fe := range pv.Files {
				rel := strings.TrimPrefix(fe.Path, prefix)
				if !validSkillFilePath(rel) {
					return fmt.Errorf("skill %q version %q has invalid file path %q", ps.Entry.Slug, pv.Entry.Version, rel)
				}
				data, err := bundle.ReadFile(fe.Path)
				if err != nil {
					return fmt.Errorf("read skill file %q: %w", fe.Path, err)
				}
				if int64(len(data)) > maxSkillFileSize {
					return fmt.Errorf("skill %q file %q exceeds %d byte limit", ps.Entry.Slug, rel, maxSkillFileSize)
				}
				objectPath := storagePath + "/" + pv.Entry.Version + "/" + rel
				if _, err := stor.Upload(ctx, objectPath, bytes.NewReader(data), storage.UploadOptions{}); err != nil {
					return fmt.Errorf("upload skill %q version %q file %q: %w", ps.Entry.Slug, pv.Entry.Version, rel, err)
				}
				manifest = append(manifest, store.TemplateFile{
					Path: rel,
					Size: int64(len(data)),
					Hash: transfer.HashBytes(data),
					Mode: fe.Mode,
				})
			}

			sv.Status = store.SkillVersionStatusPublished
			sv.Files = manifest
			sv.ContentHash = computeSkillContentHash(manifest)
			if err := s.store.UpdateSkillVersion(ctx, sv); err != nil {
				return fmt.Errorf("publish skill %q version %q: %w", ps.Entry.Slug, pv.Entry.Version, err)
			}
		}
	}

	return nil
}

func (s *Server) importProjectSkillInjections(
	ctx context.Context,
	planned []projectbundle.SkillInjectionEntry,
	projectID, callerID, managedBy string,
	rollback *[]func(),
) error {
	if len(planned) == 0 {
		return nil
	}

	injections := make([]store.SkillInjection, len(planned))
	for i, si := range planned {
		injections[i] = store.SkillInjection{
			SkillURI:  rebindSkillInjectionForImport(si.URI, projectID),
			SkillAs:   si.As,
			Optional:  si.Optional,
			SortOrder: si.SortOrder,
			ManagedBy: managedBy,
		}
	}

	if err := s.store.SetSkillInjections(ctx, store.SkillInjectionScopeProject, projectID, injections, callerID); err != nil {
		return err
	}

	*rollback = append(*rollback, func() {
		rbCtx := context.WithoutCancel(ctx)
		if _, err := s.store.DeleteSkillInjectionsByScope(rbCtx, store.SkillInjectionScopeProject, projectID); err != nil {
			slog.Warn("project import rollback: failed to delete skill injections",
				"project_id", projectID, "error", err)
		}
	})

	return nil
}

// rebindSkillInjectionForImport normalizes rawURI via api.NormalizeSkillURI
// and rewrites scope-relative project URIs (skill://project/<name>[@<version>])
// to bind explicitly to the newly imported project's ID, leaving external URIs
// normalized.
func rebindSkillInjectionForImport(rawURI, newProjectID string) string {
	normalized, err := api.NormalizeSkillURI(rawURI)
	if err != nil {
		return rawURI
	}
	u, err := api.ParseSkillURI(normalized)
	if err != nil {
		return normalized
	}
	if u.Scope == "project" && u.ScopeID == "" {
		out := "skill://project/" + newProjectID + "/" + u.Name
		if u.Version != "" && u.Version != "latest" {
			out += "@" + u.Version
		}
		return out
	}
	return normalized
}

func (s *Server) importProjectEnvVars(
	ctx context.Context,
	planned []projectbundle.EnvVarEntry,
	projectID, callerID, managedBy string,
	rollback *[]func(),
) error {
	if len(planned) == 0 {
		return nil
	}

	// Register rollback before creating any env var so partial failures clean up.
	*rollback = append(*rollback, func() {
		rbCtx := context.WithoutCancel(ctx)
		if _, err := s.store.DeleteEnvVarsByScope(rbCtx, store.ScopeProject, projectID); err != nil {
			slog.Warn("project import rollback: failed to delete env vars",
				"project_id", projectID, "error", err)
		}
	})

	for _, ev := range planned {
		// Sensitive env vars are declaration-only and are NOT created on import
		// (they appear in the setup checklist, design-1174.md §4.5, §5.1).
		if ev.Sensitive {
			continue
		}
		if msg := validateImportedEnvVarKey(ev.Key); msg != "" {
			return fmt.Errorf("%s", msg)
		}
		injectionMode := ev.InjectionMode
		if injectionMode == "" {
			injectionMode = store.InjectionModeAsNeeded
		}
		newEV := &store.EnvVar{
			ID:            api.NewUUID(),
			Key:           ev.Key,
			Value:         ev.Value,
			Scope:         store.ScopeProject,
			ScopeID:       projectID,
			Description:   ev.Description,
			Sensitive:     false,
			InjectionMode: injectionMode,
			CreatedBy:     callerID,
			ManagedBy:     managedBy,
		}
		if err := s.store.CreateEnvVar(ctx, newEV); err != nil {
			return fmt.Errorf("create env var %q: %w", ev.Key, err)
		}
	}

	return nil
}

func (s *Server) importProjectPreStartHook(
	ctx context.Context,
	planned *projecttransfer.PlannedPreStartHook,
	projectID, callerID, managedBy string,
	rollback *[]func(),
) error {
	if planned == nil {
		return nil
	}
	name := planned.Entry.Name
	if name == "" {
		name = planned.Entry.Slug
	}
	createdBy := callerID
	if userIdent, ok := GetIdentityFromContext(ctx).(UserIdentity); ok && userIdent.Email() != "" {
		createdBy = userIdent.Email()
	}
	newHook := &store.ProjectPreStartHook{
		ID:          api.NewUUID(),
		Scope:       store.PreStartHookScopeProject,
		ProjectID:   projectID,
		Name:        name,
		Slug:        planned.Entry.Slug,
		Description: planned.Entry.Description,
		Script:      planned.Script,
		Status:      store.ProjectPreStartHookStatusActive,
		CreatedBy:   createdBy,
		UpdatedBy:   createdBy,
		ManagedBy:   managedBy,
	}
	created, err := s.store.CreateProjectPreStartHook(ctx, newHook)
	if err != nil {
		return err
	}
	hookID := newHook.ID
	if created != nil && created.ID != "" {
		hookID = created.ID
	}
	*rollback = append(*rollback, func() {
		rbCtx := context.WithoutCancel(ctx)
		if delErr := s.store.DeleteProjectPreStartHook(rbCtx, hookID, projectID); delErr != nil && !errors.Is(delErr, store.ErrNotFound) {
			slog.Warn("project import rollback: failed to delete pre-start hook",
				"project_id", projectID, "hook_id", hookID, "error", delErr)
		}
	})

	// Belt-and-braces: ensure the hook is active (mirrors cloneProjectPreStartHook).
	if _, err := s.store.ActivateProjectPreStartHook(ctx, hookID, projectID); err != nil {
		slog.Warn("project import: failed to activate pre-start hook (may already be active)",
			"project_id", projectID, "hook_id", hookID, "error", err)
	}
	return nil
}
