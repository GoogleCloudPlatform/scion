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

package projecttransfer

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ExportSource is the read-only port through which Collector reads a project's
// exportable resources.
type ExportSource interface {
	GetProject(ctx context.Context, projectID string) (*store.Project, error)
	ListProjectTemplates(ctx context.Context, projectID string) ([]store.Template, error)
	ReadTemplateFiles(ctx context.Context, tmpl *store.Template) ([]projectbundle.FileContent, error)
}

// ExportMetadataOverride holds optional caller-supplied manifest metadata.
type ExportMetadataOverride struct {
	Name        string   `json:"name,omitempty"`
	DisplayName string   `json:"displayName,omitempty"`
	Version     string   `json:"version,omitempty"`
	Description string   `json:"description,omitempty"`
	License     string   `json:"license,omitempty"`
	Homepage    string   `json:"homepage,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

// CollectResult holds the assembled manifest and files ready for
// projectbundle.Write.
type CollectResult struct {
	Manifest *projectbundle.Manifest
	Files    []projectbundle.FileContent
	Warnings []string
}

// Collector gathers a project's portable resources into a bundle manifest and
// file list. In Phase 1, Collector collects metadata and project-scoped
// templates only.
type Collector struct {
	ScionVersion string
	Now          func() time.Time
}

// Collect reads the source project and its project-scoped templates via src.
func (c *Collector) Collect(ctx context.Context, src ExportSource, projectID string, meta *ExportMetadataOverride) (*CollectResult, error) {
	project, err := src.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}

	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC().Truncate(time.Second)

	name := api.Slugify(project.Slug)
	if name == "" {
		name = api.Slugify(project.Name)
	}
	if name == "" {
		name = "project"
	}
	displayName := project.Name

	m := &projectbundle.Manifest{
		APIVersion: projectbundle.APIVersionV1Alpha1,
		Kind:       projectbundle.KindProjectTemplateBundle,
		Metadata: projectbundle.Metadata{
			Name:        name,
			DisplayName: displayName,
			ExportedAt:  &now,
		},
		Generator: &projectbundle.Generator{
			ScionVersion: c.ScionVersion,
		},
	}

	if meta != nil {
		if strings.TrimSpace(meta.Name) != "" {
			m.Metadata.Name = strings.TrimSpace(meta.Name)
		}
		if strings.TrimSpace(meta.DisplayName) != "" {
			m.Metadata.DisplayName = strings.TrimSpace(meta.DisplayName)
		}
		if strings.TrimSpace(meta.Version) != "" {
			m.Metadata.Version = strings.TrimSpace(meta.Version)
		}
		if strings.TrimSpace(meta.Description) != "" {
			m.Metadata.Description = strings.TrimSpace(meta.Description)
		}
		if strings.TrimSpace(meta.License) != "" {
			m.Metadata.License = strings.TrimSpace(meta.License)
		}
		if strings.TrimSpace(meta.Homepage) != "" {
			m.Metadata.Homepage = strings.TrimSpace(meta.Homepage)
		}
		if len(meta.Tags) > 0 {
			m.Metadata.Tags = append([]string(nil), meta.Tags...)
		}
	}

	templates, err := src.ListProjectTemplates(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("list project templates: %w", err)
	}
	sort.Slice(templates, func(i, j int) bool {
		return templates[i].Slug < templates[j].Slug
	})

	var (
		files    []projectbundle.FileContent
		warnings []string
	)
	for i := range templates {
		tmpl := &templates[i]
		if tmpl.Status != store.TemplateStatusActive {
			warnings = append(warnings, fmt.Sprintf("template %q has status %q and was omitted from the bundle", tmpl.Slug, tmpl.Status))
			continue
		}
		tmplFiles, err := src.ReadTemplateFiles(ctx, tmpl)
		if err != nil {
			return nil, fmt.Errorf("read template %q files: %w", tmpl.Slug, err)
		}
		if len(tmplFiles) == 0 {
			warnings = append(warnings, fmt.Sprintf("template %q has no files and was omitted from the bundle", tmpl.Slug))
			continue
		}
		basePath := "templates/" + tmpl.Slug
		m.Templates = append(m.Templates, projectbundle.TemplateEntry{
			Slug:        tmpl.Slug,
			Name:        tmpl.Name,
			DisplayName: tmpl.DisplayName,
			Description: tmpl.Description,
			Path:        basePath,
		})
		for _, f := range tmplFiles {
			rel := strings.TrimPrefix(f.Path, "/")
			files = append(files, projectbundle.FileContent{
				Path: basePath + "/" + rel,
				Data: f.Data,
				Mode: f.Mode,
			})
		}
	}

	return &CollectResult{
		Manifest: m,
		Files:    files,
		Warnings: warnings,
	}, nil
}
