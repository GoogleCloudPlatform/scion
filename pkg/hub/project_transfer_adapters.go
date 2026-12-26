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
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hostedguard"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/templateoverrides"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/Masterminds/semver/v3"
)

// Server-managed import provenance and checklist annotations written once by
// the import executor inside createProjectWithOwner (design-1174.md §4.6, §4.11.1).
const (
	AnnotationBundlePrefix       = "scion.io/bundle-"
	AnnotationBundleName         = "scion.io/bundle-name"
	AnnotationBundleVersion      = "scion.io/bundle-version"
	AnnotationBundleDigest       = "scion.io/bundle-digest"
	AnnotationBundleSource       = "scion.io/bundle-source"
	AnnotationBundleImportedAt   = "scion.io/bundle-imported-at"
	AnnotationBundleRequirements = "scion.io/bundle-requirements"

	maxBundleRequirementsAnnotationBytes = 16 * 1024
)

// changesBundleProvenanceAnnotations reports whether replacing stored
// annotations with patched adds, removes, or changes any key under
// AnnotationBundlePrefix (design-1174.md §4.6, AC-S8).
func changesBundleProvenanceAnnotations(stored, patched map[string]string) bool {
	for k, sv := range stored {
		if !strings.HasPrefix(k, AnnotationBundlePrefix) {
			continue
		}
		if pv, ok := patched[k]; !ok || pv != sv {
			return true
		}
	}
	for k, pv := range patched {
		if !strings.HasPrefix(k, AnnotationBundlePrefix) {
			continue
		}
		if sv, ok := stored[k]; !ok || sv != pv {
			return true
		}
	}
	return false
}

// bundleRequirementsAnnotation is the compact JSON payload persisted under
// AnnotationBundleRequirements for stateless post-import checklist computation.
type bundleRequirementsAnnotation struct {
	RequiredSecrets  []api.RequiredSecret        `json:"requiredSecrets,omitempty"`
	SensitiveEnvVars []bundleSensitiveDecl       `json:"sensitiveEnvVars,omitempty"`
	Requirements     *projectbundle.Requirements `json:"requirements,omitempty"`
}

type bundleSensitiveDecl struct {
	Key         string `json:"key"`
	Description string `json:"description,omitempty"`
}

func encodeBundleRequirementsAnnotation(plan *projecttransfer.ImportPlan) (string, error) {
	var payload bundleRequirementsAnnotation
	if len(plan.RequiredSecrets) > 0 {
		payload.RequiredSecrets = append([]api.RequiredSecret(nil), plan.RequiredSecrets...)
	}
	for _, ev := range plan.EnvVars {
		if ev.Sensitive {
			payload.SensitiveEnvVars = append(payload.SensitiveEnvVars, bundleSensitiveDecl{
				Key:         ev.Key,
				Description: ev.Description,
			})
		}
	}
	if plan.Requirements != nil &&
		(len(plan.Requirements.GlobalTemplates) > 0 ||
			len(plan.Requirements.GlobalHarnessConfigs) > 0 ||
			len(plan.Requirements.Skills) > 0 ||
			len(plan.Requirements.Profiles) > 0 ||
			len(plan.Requirements.Integrations) > 0 ||
			plan.Requirements.MinScionVersion != "") {
		cp := *plan.Requirements
		payload.Requirements = &cp
	}
	if len(payload.RequiredSecrets) == 0 && len(payload.SensitiveEnvVars) == 0 && payload.Requirements == nil {
		return "", nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode bundle-requirements annotation: %w", err)
	}
	if len(raw) > maxBundleRequirementsAnnotationBytes {
		// Gracefully truncate long descriptions on rune boundaries before
		// failing on the 16 KiB cap.
		for i := range payload.RequiredSecrets {
			payload.RequiredSecrets[i].Description = truncateUTF8Runes(payload.RequiredSecrets[i].Description, 80)
		}
		for i := range payload.SensitiveEnvVars {
			payload.SensitiveEnvVars[i].Description = truncateUTF8Runes(payload.SensitiveEnvVars[i].Description, 80)
		}
		raw, err = json.Marshal(payload)
		if err != nil {
			return "", fmt.Errorf("encode bundle-requirements annotation: %w", err)
		}
	}
	if len(raw) > maxBundleRequirementsAnnotationBytes {
		return "", fmt.Errorf("bundle-requirements annotation exceeds %d byte limit (%d bytes)",
			maxBundleRequirementsAnnotationBytes, len(raw))
	}
	return string(raw), nil
}

func truncateUTF8Runes(s string, maxRunes int) string {
	if maxRunes <= 3 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-3]) + "..."
}

// computeProjectImportChecklist statelessly re-derives the post-import setup
// checklist from project.Annotations[AnnotationBundleRequirements] and the
// project's current secrets, env vars, and Hub target facts (§4.11.1, AC-F9).
func (s *Server) computeProjectImportChecklist(ctx context.Context, project *store.Project) ([]projecttransfer.ChecklistItem, error) {
	if project == nil || len(project.Annotations) == 0 {
		return nil, nil
	}
	raw := strings.TrimSpace(project.Annotations[AnnotationBundleRequirements])
	if raw == "" {
		return nil, nil
	}
	var payload bundleRequirementsAnnotation
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, fmt.Errorf("decode bundle-requirements annotation: %w", err)
	}

	var checklist []projecttransfer.ChecklistItem

	// Load project-scope non-internal secrets when checking either required
	// secrets or sensitive env declarations (a secret env var satisfies a
	// sensitive-env checklist item as well).
	var existingSecrets map[string]bool
	if len(payload.RequiredSecrets) > 0 || len(payload.SensitiveEnvVars) > 0 {
		secrets, err := s.store.ListSecrets(ctx, store.SecretFilter{
			Scope:   store.ScopeProject,
			ScopeID: project.ID,
		})
		if err != nil {
			return nil, fmt.Errorf("list project secrets: %w", err)
		}
		existingSecrets = make(map[string]bool, len(secrets))
		for _, sec := range secrets {
			if sec.SecretType != store.SecretTypeInternal {
				existingSecrets[sec.Key] = true
			}
		}
	}

	// 1. Check required secrets against current project-scope secrets.
	for _, rs := range payload.RequiredSecrets {
		if existingSecrets[rs.Key] {
			continue
		}
		checklist = append(checklist, projecttransfer.ChecklistItem{
			Kind:               "secret",
			Key:                rs.Key,
			SecretType:         rs.Type,
			Target:             rs.Target,
			Description:        rs.Description,
			AlternativeEnvKeys: append([]string(nil), rs.AlternativeEnvKeys...),
		})
	}

	// 2. Check declaration-only sensitive env vars against current project env
	//    vars and project-scope secrets.
	if len(payload.SensitiveEnvVars) > 0 {
		envVars, err := s.store.ListEnvVars(ctx, store.EnvVarFilter{
			Scope:   store.ScopeProject,
			ScopeID: project.ID,
		})
		if err != nil {
			return nil, fmt.Errorf("list project env vars: %w", err)
		}
		existingEnv := make(map[string]bool, len(envVars))
		for _, ev := range envVars {
			if ev.Value != "" {
				existingEnv[ev.Key] = true
			}
		}
		for _, decl := range payload.SensitiveEnvVars {
			if existingEnv[decl.Key] || existingSecrets[decl.Key] {
				continue
			}
			checklist = append(checklist, projecttransfer.ChecklistItem{
				Kind:        "env",
				Key:         decl.Key,
				Description: decl.Description,
			})
		}
	}

	// 3. Re-evaluate advisory Hub requirements against current TargetFacts.
	if payload.Requirements != nil {
		facts := s.buildImportTargetFacts(ctx)
		reqItems, _, err := projecttransfer.EvaluateRequirements(payload.Requirements, facts)
		if err != nil {
			return nil, err
		}
		checklist = append(checklist, reqItems...)
	}

	return checklist, nil
}

// hubExportSource adapts Server's store and storage to projecttransfer.ExportSource.
type hubExportSource struct {
	s *Server
}

func (a *hubExportSource) GetProject(ctx context.Context, projectID string) (*store.Project, error) {
	return a.s.store.GetProject(ctx, projectID)
}

func (a *hubExportSource) ListProjectTemplates(ctx context.Context, projectID string) ([]store.Template, error) {
	res, err := a.s.store.ListTemplates(ctx, store.TemplateFilter{
		Scope:   store.TemplateScopeProject,
		ScopeID: projectID,
	}, store.ListOptions{Limit: 500})
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (a *hubExportSource) ReadTemplateFiles(ctx context.Context, tmpl *store.Template) ([]projectbundle.FileContent, error) {
	if len(tmpl.Files) == 0 || tmpl.StoragePath == "" {
		return nil, nil
	}
	stor := a.s.GetStorage()
	if stor == nil {
		return nil, errTemplateStorageNotConfigured
	}
	limits := a.s.projectBundleLimits()
	out := make([]projectbundle.FileContent, 0, len(tmpl.Files))
	for _, tf := range tmpl.Files {
		objPath := templateObjectPath(tmpl, tf)
		rc, _, err := stor.Download(ctx, objPath)
		if err != nil {
			return nil, fmt.Errorf("download template %q file %q: %w", tmpl.Slug, tf.Path, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, limits.MaxTemplateFileBytes+1))
		_ = rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read template %q file %q: %w", tmpl.Slug, tf.Path, readErr)
		}
		if int64(len(data)) > limits.MaxTemplateFileBytes {
			return nil, &projectbundle.Error{
				Code:    projectbundle.ErrCodeBundleTooLarge,
				Path:    "templates/" + tmpl.Slug + "/" + tf.Path,
				Message: fmt.Sprintf("template file exceeds limit of %d bytes", limits.MaxTemplateFileBytes),
			}
		}
		out = append(out, projectbundle.FileContent{
			Path: tf.Path,
			Data: data,
			Mode: parseTemplateFileMode(tf.Mode),
		})
	}
	return out, nil
}

func (a *hubExportSource) ListProjectHarnessConfigs(ctx context.Context, projectID string) ([]store.HarnessConfig, error) {
	res, err := a.s.store.ListHarnessConfigs(ctx, store.HarnessConfigFilter{
		Scope:   store.HarnessConfigScopeProject,
		ScopeID: projectID,
	}, store.ListOptions{Limit: 500})
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (a *hubExportSource) ReadHarnessConfigFiles(ctx context.Context, hc *store.HarnessConfig) ([]projectbundle.FileContent, error) {
	if len(hc.Files) == 0 || hc.StoragePath == "" {
		return nil, nil
	}
	stor := a.s.GetStorage()
	if stor == nil {
		return nil, errHarnessConfigStorageNotConfigured
	}
	limits := a.s.projectBundleLimits()
	out := make([]projectbundle.FileContent, 0, len(hc.Files))
	for _, tf := range hc.Files {
		objPath := a.s.harnessConfigObjectPath(hc, tf)
		rc, _, err := stor.Download(ctx, objPath)
		if err != nil {
			return nil, fmt.Errorf("download harness config %q file %q: %w", hc.Slug, tf.Path, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, limits.MaxHarnessConfigFileBytes+1))
		_ = rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read harness config %q file %q: %w", hc.Slug, tf.Path, readErr)
		}
		if int64(len(data)) > limits.MaxHarnessConfigFileBytes {
			return nil, &projectbundle.Error{
				Code:    projectbundle.ErrCodeBundleTooLarge,
				Path:    "harness-configs/" + hc.Slug + "/" + tf.Path,
				Message: fmt.Sprintf("harness config file exceeds limit of %d bytes", limits.MaxHarnessConfigFileBytes),
			}
		}
		out = append(out, projectbundle.FileContent{
			Path: tf.Path,
			Data: data,
			Mode: parseTemplateFileMode(tf.Mode),
		})
	}
	return out, nil
}

func (a *hubExportSource) ListProjectSkills(ctx context.Context, projectID string) ([]store.Skill, error) {
	res, err := a.s.store.ListSkills(ctx, store.SkillFilter{
		Scope:   store.SkillScopeProject,
		ScopeID: projectID,
		Status:  "active",
	}, store.ListOptions{Limit: 200})
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (a *hubExportSource) ListSkillVersions(ctx context.Context, skillID string) ([]store.SkillVersion, error) {
	res, err := a.s.store.ListSkillVersions(ctx, skillID, store.SkillVersionFilter{}, store.ListOptions{Limit: 200})
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

func (a *hubExportSource) ReadSkillVersionFiles(ctx context.Context, skill *store.Skill, ver *store.SkillVersion) ([]projectbundle.FileContent, error) {
	if len(ver.Files) == 0 || skill.StoragePath == "" {
		return nil, nil
	}
	stor := a.s.GetStorage()
	if stor == nil {
		return nil, errors.New("storage not configured")
	}
	limits := a.s.projectBundleLimits()
	maxFile := limits.MaxSkillFileBytes
	if int64(maxSkillFileSize) < maxFile {
		maxFile = int64(maxSkillFileSize)
	}
	out := make([]projectbundle.FileContent, 0, len(ver.Files))
	for _, sf := range ver.Files {
		if !validSkillFilePath(sf.Path) {
			return nil, fmt.Errorf("skill %q version %q has invalid file path %q", skill.Slug, ver.Version, sf.Path)
		}
		objPath := skill.StoragePath + "/" + ver.Version + "/" + sf.Path
		rc, _, err := stor.Download(ctx, objPath)
		if err != nil {
			return nil, fmt.Errorf("download skill %q version %q file %q: %w", skill.Slug, ver.Version, sf.Path, err)
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, maxFile+1))
		_ = rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read skill %q version %q file %q: %w", skill.Slug, ver.Version, sf.Path, readErr)
		}
		if int64(len(data)) > maxFile {
			return nil, &projectbundle.Error{
				Code:    projectbundle.ErrCodeBundleTooLarge,
				Path:    "skills/" + skill.Slug + "/" + ver.Version + "/" + sf.Path,
				Message: fmt.Sprintf("skill file exceeds limit of %d bytes", maxFile),
			}
		}
		out = append(out, projectbundle.FileContent{
			Path: sf.Path,
			Data: data,
			Mode: parseTemplateFileMode(sf.Mode),
		})
	}
	return out, nil
}

func (a *hubExportSource) ListProjectSkillInjections(ctx context.Context, projectID string) ([]store.SkillInjection, error) {
	return a.s.store.ListSkillInjections(ctx, store.SkillInjectionScopeProject, projectID)
}

func (a *hubExportSource) ListProjectEnvVars(ctx context.Context, projectID string) ([]store.EnvVar, error) {
	return a.s.store.ListEnvVars(ctx, store.EnvVarFilter{
		Scope:   store.ScopeProject,
		ScopeID: projectID,
	})
}

func (a *hubExportSource) ListProjectSecrets(ctx context.Context, projectID string) ([]store.Secret, error) {
	return a.s.store.ListSecrets(ctx, store.SecretFilter{
		Scope:   store.ScopeProject,
		ScopeID: projectID,
	})
}

func (a *hubExportSource) GetActiveProjectPreStartHook(ctx context.Context, projectID string) (*store.ProjectPreStartHook, error) {
	return a.s.store.GetActiveProjectPreStartHook(ctx, projectID)
}

func parseTemplateFileMode(modeStr string) os.FileMode {
	if modeStr == "" {
		return 0o644
	}
	v, err := strconv.ParseUint(modeStr, 8, 32)
	if err != nil {
		return 0o644
	}
	return projectbundle.NormalizeMode(os.FileMode(v))
}

func (s *Server) projectBundleLimits() projectbundle.Limits {
	var l projectbundle.Limits
	if s.workstation {
		l = projectbundle.WorkstationLimits()
	} else {
		l = projectbundle.HostedLimits()
	}
	cfg := s.config.ProjectBundles
	if cfg.MaxCompressedBytes > 0 {
		l.MaxCompressedBytes = cfg.MaxCompressedBytes
	}
	if cfg.MaxUnpackedBytes > 0 {
		l.MaxUnpackedBytes = cfg.MaxUnpackedBytes
	}
	if cfg.MaxFiles > 0 {
		l.MaxFiles = cfg.MaxFiles
	}
	if cfg.MaxPathBytes > 0 {
		l.MaxPathBytes = cfg.MaxPathBytes
	}
	if cfg.MaxManifestBytes > 0 {
		l.MaxManifestBytes = cfg.MaxManifestBytes
	}
	if cfg.MaxYAMLNodes > 0 {
		l.MaxYAMLNodes = cfg.MaxYAMLNodes
	}
	if cfg.MaxYAMLDepth > 0 {
		l.MaxYAMLDepth = cfg.MaxYAMLDepth
	}
	if cfg.MaxTemplateFileBytes > 0 {
		l.MaxTemplateFileBytes = cfg.MaxTemplateFileBytes
	}
	if cfg.MaxHarnessConfigFileBytes > 0 {
		l.MaxHarnessConfigFileBytes = cfg.MaxHarnessConfigFileBytes
	}
	if cfg.MaxSkillFileBytes > 0 {
		l.MaxSkillFileBytes = cfg.MaxSkillFileBytes
	}
	if cfg.MaxHookFileBytes > 0 {
		l.MaxHookFileBytes = cfg.MaxHookFileBytes
	}
	if cfg.MaxReadmeBytes > 0 {
		l.MaxReadmeBytes = cfg.MaxReadmeBytes
	}
	if cfg.MaxTemplates > 0 {
		l.MaxTemplates = cfg.MaxTemplates
	}
	if cfg.MaxHarnessConfigs > 0 {
		l.MaxHarnessConfigs = cfg.MaxHarnessConfigs
	}
	if cfg.MaxSkills > 0 {
		l.MaxSkills = cfg.MaxSkills
	}
	if cfg.MaxEnvVars > 0 {
		l.MaxEnvVars = cfg.MaxEnvVars
	}
	return l
}

func (s *Server) projectBundleImportTimeout() time.Duration {
	d, err := s.config.ProjectBundles.EffectiveImportTimeout(s.workstation)
	if err != nil {
		if s.workstation {
			return config.DefaultProjectBundleImportTimeoutWorkstation
		}
		return config.DefaultProjectBundleImportTimeoutHosted
	}
	return d
}

func (s *Server) buildImportTargetFacts(ctx context.Context) projecttransfer.TargetFacts {
	return projecttransfer.TargetFacts{
		Hosted:       !s.workstation,
		ScionVersion: version.Version,
		TemplateShadowsGlobal: func(name, slug string) (bool, error) {
			shadows, _, err := s.templateShadowsGlobal(ctx, name, slug)
			return shadows, err
		},
		HarnessConfigShadowsGlobal: func(name, slug string) (bool, error) {
			shadows, _, err := s.harnessConfigShadowsGlobal(ctx, name, slug)
			return shadows, err
		},
		SkillExists: func(uri string) bool {
			u, err := api.ParseSkillURI(uri)
			if err != nil || u.Name == "" {
				return false
			}
			if u.Scope == "global" || u.Scope == "" {
				_, err := s.store.GetSkillBySlug(ctx, u.Name, store.SkillScopeGlobal, "")
				if err == nil {
					return true
				}
				if errors.Is(err, store.ErrNotFound) {
					return false
				}
				// Transient/unexpected store error: do not falsely mark as missing.
				return true
			}
			// Registry/platform URIs cannot be verified locally; do not falsely warn.
			return true
		},
	}
}

// validateImportPlan runs all per-resource security and configuration checks
// that direct creation and commit paths enforce, recording any failures as
// PlanViolations so dryRun fails early with the same errors as real import.
// It also returns the validated (and role-clamped) portable ProjectSettings
// ready to apply to the new project's annotations.
func (s *Server) validateImportPlan(
	ctx context.Context,
	b *projectbundle.Bundle,
	plan *projecttransfer.ImportPlan,
) *hubclient.ProjectSettings {
	s.validatePlannedTemplates(ctx, b, plan)
	s.validatePlannedHarnessConfigs(ctx, b, plan)
	s.validatePlannedSkills(plan)
	s.validatePlannedSkillInjections(plan)
	s.validatePlannedEnvAndSecrets(plan)
	s.validatePlannedPreStartHook(ctx, plan)
	s.validatePlannedWorkspace(plan)
	if _, err := encodeBundleRequirementsAnnotation(plan); err != nil {
		plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
			Code:    projectbundle.ErrCodeBundleTooLarge,
			Message: err.Error(),
		})
	}
	return s.validateAndPrepareImportedSettings(plan)
}

// validatePlannedTemplates runs the same template security and config checks
// that direct creation and commitTemplateFiles enforce, recording any failures
// as PlanViolations so dryRun fails early with the same errors.
func (s *Server) validatePlannedTemplates(ctx context.Context, b *projectbundle.Bundle, plan *projecttransfer.ImportPlan) {
	for _, pt := range plan.Templates {
		itemID := "template/" + pt.Entry.Slug
		prefix := pt.Entry.EffectivePath() + "/"

		manifestFiles := make([]store.TemplateFile, 0, len(pt.Files))
		for _, fe := range pt.Files {
			rel := strings.TrimPrefix(fe.Path, prefix)
			manifestFiles = append(manifestFiles, store.TemplateFile{
				Path: rel,
				Size: fe.Size,
				Hash: "sha256:" + fe.SHA256,
				Mode: fe.Mode,
			})
		}

		read := func(_ context.Context, relPath string) ([]byte, error) {
			fullPath := prefix + relPath
			if override, ok := pt.FileOverrides[fullPath]; ok {
				return override, nil
			}
			return b.ReadFile(fullPath)
		}

		// 1. Check bundled harness configs (provisioner usability + hostedguard).
		if err := checkBundledHarnessConfigs(ctx, read, manifestFiles); err != nil {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  itemID,
				Code:    harnessConfigUnusableErrorCode,
				Message: err.Error(),
			})
		}
		if s.checksHostedTemplate(store.TemplateScopeProject) {
			if err := hostedTemplateHarnessConfigsRefusal(ctx, pt.Entry.Slug, read, manifestFiles, "", false); err != nil {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  itemID,
					Code:    hostedguard.ErrorCode,
					Message: err.Error(),
				})
			}
		}

		// 2. Check effective scion-agent.yaml against hostedguard and
		//    hub.template_config_validation.
		data, cfgName, err := readTemplateAgentConfig(ctx, read, manifestFiles)
		if err != nil {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  itemID,
				Code:    projectbundle.ErrCodeInvalidBundle,
				Message: err.Error(),
			})
			continue
		}
		if cfgName != "" {
			if !s.workstation {
				cfg, parseErr := config.ParseScionAgentConfig(cfgName, data)
				if parseErr != nil {
					plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
						ItemID:  itemID,
						Code:    ErrCodeValidationError,
						Message: fmt.Sprintf("template %q: invalid %s: %v", pt.Entry.Slug, cfgName, parseErr),
					})
				} else if cfg != nil {
					if herr := hostedguard.CheckMemberConfig(cfg, hostedguard.Origin{Kind: hostedguard.OriginAgentConfig}, ""); herr != nil {
						plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
							ItemID:  itemID,
							Code:    hostedguard.ErrorCode,
							Message: fmt.Sprintf("template %q: %s", pt.Entry.Slug, herr.Error()),
						})
					}
				}
			}
			if err := s.validateTemplateAgentConfigBytes(ctx, pt.Entry.Slug, cfgName, data); err != nil {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  itemID,
					Code:    ErrCodeValidationError,
					Message: err.Error(),
				})
			}
		}
	}
}

// validatePlannedHarnessConfigs runs the same harness-config security and
// provisioner checks that commitHarnessConfigFiles enforces.
func (s *Server) validatePlannedHarnessConfigs(_ context.Context, b *projectbundle.Bundle, plan *projecttransfer.ImportPlan) {
	for _, phc := range plan.HarnessConfigs {
		itemID := "harness-config/" + phc.Entry.Slug
		prefix := phc.Entry.Path + "/"

		manifestFiles := make([]store.TemplateFile, 0, len(phc.Files))
		var (
			configYAML []byte
			hasConfig  bool
		)
		for _, fe := range phc.Files {
			rel := strings.TrimPrefix(fe.Path, prefix)
			manifestFiles = append(manifestFiles, store.TemplateFile{
				Path: rel,
				Size: fe.Size,
				Hash: "sha256:" + fe.SHA256,
				Mode: fe.Mode,
			})
			if rel == harnessConfigYAMLPath {
				data, err := b.ReadFile(fe.Path)
				if err != nil {
					plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
						ItemID:  itemID,
						Code:    projectbundle.ErrCodeInvalidBundle,
						Message: fmt.Sprintf("harness config %q: failed to read %s: %v", phc.Entry.Slug, rel, err),
					})
					continue
				}
				configYAML = data
				hasConfig = true
			}
		}

		if err := validateManifestFilePaths(manifestFiles); err != nil {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  itemID,
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("harness config %q: %v", phc.Entry.Slug, err),
			})
		}

		hcName := phc.Entry.Name
		if hcName == "" {
			hcName = phc.Entry.Slug
		}
		if hasConfig {
			if perr := unusableProvisionerInYAML(hcName, configYAML); perr != nil {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  itemID,
					Code:    harnessConfigUnusableErrorCode,
					Message: perr.Error(),
				})
			}
		}
		if s.checksHostedHarnessConfig(store.HarnessConfigScopeProject) {
			if err := hostedHarnessConfigManifestRefusal(hcName, manifestFiles); err != nil {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  itemID,
					Code:    hostedguard.ErrorCode,
					Message: err.Error(),
				})
			}
			if err := hostedHarnessConfigYAMLRefusal(hcName, configYAML, hasConfig, ""); err != nil {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  itemID,
					Code:    hostedguard.ErrorCode,
					Message: err.Error(),
				})
			}
		}
	}
}

func (s *Server) validatePlannedSkills(plan *projecttransfer.ImportPlan) {
	for _, ps := range plan.Skills {
		itemID := "skill/" + ps.Entry.Slug
		if err := api.ValidateSkillName(ps.Entry.Slug); err != nil {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  itemID,
				Code:    ErrCodeValidationError,
				Message: err.Error(),
			})
		}
		if ps.Entry.Name != "" {
			if err := api.ValidateSkillName(ps.Entry.Name); err != nil {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  itemID,
					Code:    ErrCodeValidationError,
					Message: fmt.Sprintf("skill %q name %q is invalid: %v", ps.Entry.Slug, ps.Entry.Name, err),
				})
			} else if ps.Entry.Name != ps.Entry.Slug {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  itemID,
					Code:    ErrCodeValidationError,
					Message: fmt.Sprintf("skill %q name %q must match slug", ps.Entry.Slug, ps.Entry.Name),
				})
			}
		}
		for _, pv := range ps.Versions {
			if _, err := semver.NewVersion(pv.Entry.Version); err != nil {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  itemID,
					Code:    ErrCodeValidationError,
					Message: fmt.Sprintf("skill %q version %q is not valid semver: %v", ps.Entry.Slug, pv.Entry.Version, err),
				})
			}
			if len(pv.Files) > projectbundle.MaxSkillFilesPerVersion {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  itemID,
					Code:    projectbundle.ErrCodeBundleTooLarge,
					Message: fmt.Sprintf("skill %q version %q has %d files, exceeding limit of %d", ps.Entry.Slug, pv.Entry.Version, len(pv.Files), projectbundle.MaxSkillFilesPerVersion),
				})
			}
			prefix := pv.Entry.Path + "/"
			hasSkillMD := false
			for _, fe := range pv.Files {
				rel := strings.TrimPrefix(fe.Path, prefix)
				if !validSkillFilePath(rel) {
					plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
						ItemID:  itemID,
						Code:    ErrCodeValidationError,
						Message: fmt.Sprintf("skill %q version %q has invalid file path %q", ps.Entry.Slug, pv.Entry.Version, rel),
					})
				}
				if fe.Size > maxSkillFileSize {
					plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
						ItemID:  itemID,
						Code:    projectbundle.ErrCodeBundleTooLarge,
						Message: fmt.Sprintf("skill %q version %q file %q exceeds %d byte limit", ps.Entry.Slug, pv.Entry.Version, rel, maxSkillFileSize),
					})
				}
				if rel == "SKILL.md" {
					hasSkillMD = true
				}
			}
			if !hasSkillMD {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  itemID,
					Code:    ErrCodeValidationError,
					Message: fmt.Sprintf("skill %q version %q is missing SKILL.md", ps.Entry.Slug, pv.Entry.Version),
				})
			}
		}
	}
}

func (s *Server) validatePlannedSkillInjections(plan *projecttransfer.ImportPlan) {
	seen := make(map[string]bool, len(plan.SkillInjections))
	for _, si := range plan.SkillInjections {
		trimmed := strings.TrimSpace(si.URI)
		lower := strings.ToLower(trimmed)
		// Mirror export rules: reject GitHub skill sources on import so a bundle
		// cannot silently bind project secrets by name or pull unpreviewed remote
		// instructions without acknowledgement.
		if strings.HasPrefix(lower, "gh://") ||
			strings.HasPrefix(lower, "https://github.com/") ||
			strings.HasPrefix(lower, "http://github.com/") {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "skill-injection/" + api.SkillURIWithoutQuery(trimmed),
				Code:    ErrCodeValidationError,
				Message: "GitHub skill source injections are not portable in v1",
			})
			continue
		}
		normalized, err := api.NormalizeSkillURI(trimmed)
		if err != nil {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "skill-injection/" + api.SkillURIWithoutQuery(trimmed),
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("invalid skill injection URI: %v", err),
			})
			continue
		}
		// Defense in depth / scope pinning: reject cross-project and user-scoped
		// skill URIs on import (matching export).
		if u, parseErr := api.ParseSkillURI(normalized); parseErr == nil {
			if u.Scope == "user" {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  "skill-injection/" + normalized,
					Code:    ErrCodeValidationError,
					Message: fmt.Sprintf("user-scoped skill injection %q is not portable in v1", normalized),
				})
				continue
			}
			if u.Scope == "project" && u.ScopeID != "" {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  "skill-injection/" + normalized,
					Code:    ErrCodeValidationError,
					Message: fmt.Sprintf("cross-project skill injection %q is not portable in v1", normalized),
				})
				continue
			}
		}
		if seen[normalized] {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "skill-injection/" + normalized,
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("duplicate skill injection URI %q", normalized),
			})
			continue
		}
		seen[normalized] = true
	}
}

func (s *Server) validatePlannedEnvAndSecrets(plan *projecttransfer.ImportPlan) {
	for _, ev := range plan.EnvVars {
		itemID := "env/" + ev.Key
		if msg := validateImportedEnvVarKey(ev.Key); msg != "" {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  itemID,
				Code:    ErrCodeValidationError,
				Message: msg,
			})
		}
		if ev.Sensitive && ev.Value != "" {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  itemID,
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("sensitive env var %q must not carry a value", ev.Key),
			})
		}
		if !ev.Sensitive && ev.Value == "" {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  itemID,
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("env var %q must have a non-empty value", ev.Key),
			})
		}
	}

	for _, rs := range plan.RequiredSecrets {
		itemID := "secret/" + rs.Key
		secType := rs.Type
		if secType == "" {
			secType = store.SecretTypeEnvironment
		}
		effTarget := rs.Target
		if effTarget == "" {
			effTarget = rs.Key
		}
		if secType == store.SecretTypeEnvironment && secret.IsReservedEnvTarget(effTarget) {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  itemID,
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("required secret %q targets reserved env key %q", rs.Key, effTarget),
			})
		}
		if secType == store.SecretTypeFile {
			if err := projectbundle.ValidateFileSecretTarget(rs.Target); err != nil {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  itemID,
					Code:    ErrCodeValidationError,
					Message: fmt.Sprintf("required secret %q: %v", rs.Key, err),
				})
			}
		}
		if !s.workstation && secret.IsReservedNonHubSecret(store.ScopeProject, rs.Key, secType, rs.Target) {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  itemID,
				Code:    ErrCodeReservedTarget,
				Message: fmt.Sprintf("required secret %q targets reserved hub telemetry credentials in hosted mode", rs.Key),
			})
		}
	}
}

// validateImportedEnvVarKey enforces the same reserved-key rules as the env
// PUT path: SCION_* / GCE_METADATA_* prefixes, SCION_GIT_SSH_KEY,
// System One reserved prefixes (systemone.instance.* / SYSTEMONE_INSTANCE_*),
// and webhook endpoint signing secret prefixes.
func validateImportedEnvVarKey(key string) string {
	if secret.IsReservedEnvTarget(key) {
		return fmt.Sprintf("env var %q is reserved for scion control-plane variables", key)
	}
	if strings.EqualFold(strings.TrimSpace(key), store.ProjectGitSSHKeySecretName) {
		return fmt.Sprintf("env var %q is reserved for project Git SSH keys", key)
	}
	if isSystemOneReservedSecretKey(key) {
		return fmt.Sprintf("env var %q uses a reserved System One credential prefix", key)
	}
	if isWebhookEndpointReservedSecretKey(key) {
		return fmt.Sprintf("env var %q uses a reserved webhook endpoint signing secret prefix", key)
	}
	if isVoiceReservedSecretKey(key) {
		return fmt.Sprintf("env var %q uses a reserved voice provider secret prefix", key)
	}
	return ""
}

func (s *Server) validatePlannedPreStartHookContent(plan *projecttransfer.ImportPlan) {
	if plan.PreStartHook == nil {
		return
	}
	itemID := "hook/" + plan.PreStartHook.Entry.Slug
	if strings.TrimSpace(plan.PreStartHook.Script) == "" {
		plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
			ItemID:  itemID,
			Code:    ErrCodeValidationError,
			Message: "pre-start hook script must not be empty",
		})
	}
	limits := s.projectBundleLimits()
	maxHookBytes := min(limits.MaxHookFileBytes, int64(projectPreStartHookScriptMaxBytes))
	if int64(len(plan.PreStartHook.Script)) > maxHookBytes {
		plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
			ItemID:  itemID,
			Code:    projectbundle.ErrCodeBundleTooLarge,
			Message: fmt.Sprintf("pre-start hook exceeds %d byte limit", maxHookBytes),
		})
	}
}

func (s *Server) validatePlannedPreStartHook(ctx context.Context, plan *projecttransfer.ImportPlan) {
	if plan.PreStartHook == nil {
		return
	}
	s.validatePlannedPreStartHookContent(plan)
	itemID := "hook/" + plan.PreStartHook.Entry.Slug
	// Mirror authorizePreStartHookWrite in dry run so preview matches real import (C1).
	if !sessionCredentialAllowed(ctx) {
		plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
			ItemID:  itemID,
			Code:    ErrCodeForbidden,
			Message: "importing a pre-start hook requires an interactive session credential",
		})
		return
	}
	userIdent, ok := GetIdentityFromContext(ctx).(UserIdentity)
	if !ok || s.authzService == nil || !s.authzService.CheckAccess(ctx, userIdent, Resource{Type: "project", ID: "hub"}, ActionManagePreStartHooks).Allowed {
		plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
			ItemID:  itemID,
			Code:    ErrCodeForbidden,
			Message: "importing a pre-start hook requires project.manage_pre_start_hooks permission",
		})
	}
}

func (s *Server) validatePlannedWorkspace(plan *projecttransfer.ImportPlan) {
	if plan.Project == nil || plan.Project.Workspace == nil {
		return
	}
	ws := plan.Project.Workspace
	rawRemote := trimRemote(ws.GitRemote)
	isGit := rawRemote != ""
	if isGit {
		if msg := validateCloneGitRemote(rawRemote); msg != "" {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "project/workspace",
				Code:    ErrCodeValidationError,
				Message: msg,
			})
		}
	}
	storeMode, err := projecttransfer.ManifestWorkspaceModeToStoreLabel(ws.Mode, isGit)
	if err != nil {
		plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
			ItemID:  "project/workspace",
			Code:    ErrCodeValidationError,
			Message: err.Error(),
		})
		return
	}
	if _, err := resolveCreateWorkspaceModeLabels(storeMode, nil, isGit); err != nil {
		plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
			ItemID:  "project/workspace",
			Code:    ErrCodeValidationError,
			Message: err.Error(),
		})
	}
}

// validateAndPrepareImportedSettings converts plan.Settings into a typed
// *hubclient.ProjectSettings and runs the same validation checks as
// handleProjectSettings PUT (including agent role validation and clamping to
// the Hub's maximum grantable agent role ceiling, AC-S4).
func (s *Server) validateAndPrepareImportedSettings(plan *projecttransfer.ImportPlan) *hubclient.ProjectSettings {
	if len(plan.Settings) == 0 {
		return nil
	}

	ps := &hubclient.ProjectSettings{}
	present := make(map[string]bool, len(plan.Settings))

	keys := make([]string, 0, len(plan.Settings))
	for k := range plan.Settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	asString := func(key string, raw any) (string, bool) {
		v, ok := raw.(string)
		if !ok {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "setting/" + key,
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("setting %q must be a string", key),
			})
			return "", false
		}
		return v, true
	}
	asInt := func(key string, raw any) (int, bool) {
		switch v := raw.(type) {
		case int:
			return v, true
		case int64:
			return int(v), true
		case float64:
			if float64(int(v)) != v {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  "setting/" + key,
					Code:    ErrCodeValidationError,
					Message: fmt.Sprintf("setting %q must be an integer", key),
				})
				return 0, false
			}
			return int(v), true
		default:
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "setting/" + key,
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("setting %q must be an integer", key),
			})
			return 0, false
		}
	}
	asBool := func(key string, raw any) (bool, bool) {
		v, ok := raw.(bool)
		if !ok {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "setting/" + key,
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("setting %q must be a boolean", key),
			})
			return false, false
		}
		return v, true
	}

	ensureResources := func() *hubclient.ProjectResourceSpec {
		if ps.DefaultResources == nil {
			ps.DefaultResources = &hubclient.ProjectResourceSpec{}
		}
		return ps.DefaultResources
	}

	for _, k := range keys {
		raw := plan.Settings[k]
		if raw == nil {
			continue
		}
		switch k {
		case "defaultTemplate":
			if v, ok := asString(k, raw); ok {
				ps.DefaultTemplate = v
			}
		case "defaultHarnessConfig":
			if v, ok := asString(k, raw); ok {
				ps.DefaultHarnessConfig = v
				present[projectSettingsFieldHarnessConfig] = true
			}
		case "defaultHarnessAuth":
			if v, ok := asString(k, raw); ok {
				ps.DefaultHarnessAuth = v
			}
		case "defaultModel":
			if v, ok := asString(k, raw); ok {
				ps.DefaultModel = v
			}
		case "defaultThinkingLevel":
			if v, ok := asInt(k, raw); ok {
				n := v
				ps.DefaultThinkingLevel = &n
				present[projectSettingsFieldThinkingLevel] = true
			}
		case "templateOverrides":
			if !s.experimentEnabled(experiments.ProjectTemplateOverrides) {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  "setting/templateOverrides",
					Code:    ErrCodeValidationError,
					Message: fmt.Sprintf("setting templateOverrides requires experiment %s", experiments.ProjectTemplateOverrides),
				})
				continue
			}
			parsed, err := templateoverrides.DecodeAny(raw)
			if err != nil {
				plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
					ItemID:  "setting/templateOverrides",
					Code:    ErrCodeValidationError,
					Message: err.Error(),
				})
				continue
			}
			ps.TemplateOverrides = parsed
			plan.Settings[k] = parsed
			present[projectSettingsFieldTemplateOverrides] = true
		case "telemetryEnabled":
			if v, ok := asBool(k, raw); ok {
				b := v
				ps.TelemetryEnabled = &b
				present[projectSettingsFieldTelemetryEnabled] = true
			}
		case "trajectoryCapture":
			if v, ok := asString(k, raw); ok {
				ps.TrajectoryCapture = v
				present[projectSettingsFieldTrajectoryCapture] = true
			}
		case "autoExposePortsEnabled":
			if v, ok := asBool(k, raw); ok {
				b := v
				ps.AutoExposePortsEnabled = &b
				present[projectSettingsFieldAutoExposePortsEnabled] = true
			}
		case "activeProfile":
			// Retired hosted-profile project setting; ignore on import.
		case "defaultMaxTurns":
			if v, ok := asInt(k, raw); ok {
				n := v
				ps.DefaultMaxTurns = &n
				present[projectSettingsFieldMaxTurns] = true
			}
		case "defaultMaxModelCalls":
			if v, ok := asInt(k, raw); ok {
				n := v
				ps.DefaultMaxModelCalls = &n
				present[projectSettingsFieldMaxModelCalls] = true
			}
		case "defaultMaxDuration":
			if v, ok := asString(k, raw); ok {
				ps.DefaultMaxDuration = v
				present[projectSettingsFieldMaxDuration] = true
			}
		case "defaultResourcesCpuRequest":
			if v, ok := asString(k, raw); ok {
				r := ensureResources()
				if r.Requests == nil {
					r.Requests = &hubclient.ProjectResourceList{}
				}
				r.Requests.CPU = v
			}
		case "defaultResourcesMemoryRequest":
			if v, ok := asString(k, raw); ok {
				r := ensureResources()
				if r.Requests == nil {
					r.Requests = &hubclient.ProjectResourceList{}
				}
				r.Requests.Memory = v
			}
		case "defaultResourcesCpuLimit":
			if v, ok := asString(k, raw); ok {
				r := ensureResources()
				if r.Limits == nil {
					r.Limits = &hubclient.ProjectResourceList{}
				}
				r.Limits.CPU = v
			}
		case "defaultResourcesMemoryLimit":
			if v, ok := asString(k, raw); ok {
				r := ensureResources()
				if r.Limits == nil {
					r.Limits = &hubclient.ProjectResourceList{}
				}
				r.Limits.Memory = v
			}
		case "defaultResourcesDisk":
			if v, ok := asString(k, raw); ok {
				ensureResources().Disk = v
			}
		case "maxAgentRole":
			if v, ok := asString(k, raw); ok {
				ps.MaxAgentRole = v
				present[projectSettingsFieldMaxAgentRole] = true
			}
		case "defaultAgentRole":
			if v, ok := asString(k, raw); ok {
				ps.DefaultAgentRole = v
				present[projectSettingsFieldDefaultAgentRole] = true
			}
		case "defaultInstallationAgentRole":
			if v, ok := asString(k, raw); ok {
				ps.DefaultInstallationAgentRole = v
				present[projectSettingsFieldDefaultInstallationAgentRole] = true
			}
		case "usageUnmeasuredPolicy":
			if v, ok := asString(k, raw); ok {
				ps.UsageUnmeasuredPolicy = v
				present[projectSettingsFieldUsageUnmeasuredPolicy] = true
			}
		default:
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "setting/" + k,
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("setting %q is not handled by import settings validator", k),
			})
		}
	}

	// Run settings PUT validation parity checks.
	if present[projectSettingsFieldHarnessConfig] && !harnessConfigNameAllowed(ps.DefaultHarnessConfig) {
		plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
			ItemID:  "setting/" + projectSettingsFieldHarnessConfig,
			Code:    ErrCodeValidationError,
			Message: fmt.Sprintf("invalid %s: %s", projectSettingsFieldHarnessConfig, harnessConfigNameRefusal),
		})
	}

	if present[projectSettingsFieldThinkingLevel] && ps.DefaultThinkingLevel != nil && !validDefaultThinkingLevel(*ps.DefaultThinkingLevel) {
		plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
			ItemID:  "setting/defaultThinkingLevel",
			Code:    ErrCodeValidationError,
			Message: fmt.Sprintf("invalid defaultThinkingLevel %d: must be between 1 and 100", *ps.DefaultThinkingLevel),
		})
	}

	for _, f := range []struct {
		name  string
		value *int
	}{
		{projectSettingsFieldMaxTurns, ps.DefaultMaxTurns},
		{projectSettingsFieldMaxModelCalls, ps.DefaultMaxModelCalls},
	} {
		if present[f.name] && f.value != nil && *f.value < 0 {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "setting/" + f.name,
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("invalid %s %d: must be 0 (Unlimited) or more", f.name, *f.value),
			})
		}
	}

	if present[projectSettingsFieldMaxDuration] {
		if err := api.ValidateDurationLimit(projectSettingsFieldMaxDuration, ps.DefaultMaxDuration); err != nil {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "setting/defaultMaxDuration",
				Code:    ErrCodeValidationError,
				Message: err.Error(),
			})
		}
	}

	if ceilings := s.agentLimitCeilings(); !ceilings.IsEmpty() {
		var turns, calls *int
		var dur string
		if present[projectSettingsFieldMaxTurns] {
			turns = ps.DefaultMaxTurns
		}
		if present[projectSettingsFieldMaxModelCalls] {
			calls = ps.DefaultMaxModelCalls
		}
		if present[projectSettingsFieldMaxDuration] {
			dur = ps.DefaultMaxDuration
		}
		if v := validateLimitsAgainstCeilings(
			projectSettingsFieldMaxTurns, turns,
			projectSettingsFieldMaxModelCalls, calls,
			projectSettingsFieldMaxDuration, dur,
			ceilings,
		); v != nil {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "setting/" + v.Field,
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("%s exceeds Hub limit ceiling (%s)", v.Field, v.Ceiling),
			})
		}
	}

	// Validate and clamp agent roles (AC-S4).
	hubMaxRole := AgentRole("")
	if rawHubMax := s.hubAgentDefaults().DefaultMaxAgentRole; rawHubMax != "" && ValidAgentRole(AgentRole(rawHubMax)) {
		hubMaxRole = AgentRole(rawHubMax)
	}

	validateAndClampRole := func(apiKey string, field *string, ceiling AgentRole) {
		if *field == "" {
			return
		}
		if !ValidAgentRole(AgentRole(*field)) {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "setting/" + apiKey,
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("%s must be one of none, readonly, baseline, full", apiKey),
			})
			return
		}
		if ceiling != "" {
			clamped := minRole(AgentRole(*field), ceiling)
			if string(clamped) != *field {
				plan.Warnings = append(plan.Warnings,
					fmt.Sprintf("setting %q value %q was clamped to %q by Hub role ceiling", apiKey, *field, clamped))
				*field = string(clamped)
				plan.Settings[apiKey] = *field
			}
		}
	}

	if present[projectSettingsFieldMaxAgentRole] {
		validateAndClampRole("maxAgentRole", &ps.MaxAgentRole, hubMaxRole)
	}
	effectiveCeiling := hubMaxRole
	if ps.MaxAgentRole != "" && ValidAgentRole(AgentRole(ps.MaxAgentRole)) {
		if effectiveCeiling == "" {
			effectiveCeiling = AgentRole(ps.MaxAgentRole)
		} else {
			effectiveCeiling = minRole(effectiveCeiling, AgentRole(ps.MaxAgentRole))
		}
	}
	if present[projectSettingsFieldDefaultAgentRole] {
		validateAndClampRole("defaultAgentRole", &ps.DefaultAgentRole, effectiveCeiling)
	}
	if present[projectSettingsFieldDefaultInstallationAgentRole] {
		validateAndClampRole("defaultInstallationAgentRole", &ps.DefaultInstallationAgentRole, effectiveCeiling)
	}

	if present[projectSettingsFieldUsageUnmeasuredPolicy] && ps.UsageUnmeasuredPolicy != "" {
		if !s.tokenBudgetsEnabled() {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "setting/usageUnmeasuredPolicy",
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("setting usageUnmeasuredPolicy requires experiment %s", experiments.TokenomicsTokenBudgets),
			})
		} else if ps.UsageUnmeasuredPolicy != UsageUnmeasuredPolicyAllow && ps.UsageUnmeasuredPolicy != UsageUnmeasuredPolicyDeny {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "setting/usageUnmeasuredPolicy",
				Code:    ErrCodeValidationError,
				Message: "usageUnmeasuredPolicy must be one of allow, deny",
			})
		}
	}

	if present[projectSettingsFieldTelemetryEnabled] && ps.TelemetryEnabled != nil && !*ps.TelemetryEnabled && s.telemetryEnforced() {
		plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
			ItemID:  "setting/telemetryEnabled",
			Code:    ErrCodeTelemetryEnforcedByHub,
			Message: "telemetry is enforced by the hub operator and cannot be disabled at the project level",
		})
	}

	if present[projectSettingsFieldTrajectoryCapture] && ps.TrajectoryCapture != "" {
		if !s.experimentEnabled(experiments.TokenomicsTrajectoryCapture) {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "setting/trajectoryCapture",
				Code:    ErrCodeValidationError,
				Message: fmt.Sprintf("setting trajectoryCapture requires experiment %s", experiments.TokenomicsTrajectoryCapture),
			})
		} else if !telemetrycontract.IsValidTrajectoryCapturePolicy(ps.TrajectoryCapture) {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "setting/trajectoryCapture",
				Code:    ErrCodeValidationError,
				Message: "trajectoryCapture must be one of full, metadata_only, off",
			})
		} else if (ps.TrajectoryCapture == telemetrycontract.TrajectoryCapturePolicyMetadataOnly ||
			ps.TrajectoryCapture == telemetrycontract.TrajectoryCapturePolicyOff) &&
			!s.trajectoryAllowProjectOptOut() {
			plan.Violations = append(plan.Violations, projecttransfer.PlanViolation{
				ItemID:  "setting/trajectoryCapture",
				Code:    telemetrycontract.TrajectoryErrCaptureOptOutDisallowed,
				Message: "trajectory capture opt-out is disallowed by Hub policy",
			})
		}
	}

	return ps
}
