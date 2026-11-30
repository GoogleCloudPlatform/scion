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
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hostedguard"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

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
	if s.workstation {
		return projectbundle.WorkstationLimits()
	}
	return projectbundle.HostedLimits()
}

func (s *Server) buildImportTargetFacts(ctx context.Context) (projecttransfer.TargetFacts, error) {
	facts := projecttransfer.TargetFacts{
		Hosted:              !s.workstation,
		GlobalTemplateSlugs: make(map[string]bool),
		GlobalTemplateNames: make(map[string]bool),
	}

	res, err := s.store.ListTemplates(ctx, store.TemplateFilter{
		Scope: store.TemplateScopeGlobal,
	}, store.ListOptions{Limit: 1000})
	if err != nil {
		return facts, fmt.Errorf("list global templates: %w", err)
	}
	for _, tmpl := range res.Items {
		if tmpl.Slug != "" {
			facts.GlobalTemplateSlugs[tmpl.Slug] = true
		}
		if tmpl.Name != "" {
			facts.GlobalTemplateNames[tmpl.Name] = true
		}
	}
	return facts, nil
}

// validatePlannedTemplates runs the same template security and config checks
// that direct creation and commitTemplateFiles enforce, recording any failures
// as PlanViolations so dryRun fails early with the same errors.
func (s *Server) validatePlannedTemplates(ctx context.Context, b *projectbundle.Bundle, plan *projecttransfer.ImportPlan) {
	for _, pt := range plan.Templates {
		itemID := "template/" + pt.Entry.Slug
		prefix := pt.Entry.Path + "/"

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
			return b.ReadFile(prefix + relPath)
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
