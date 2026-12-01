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
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
)

// TargetFacts captures the read-only Hub state needed to plan an import
// without mutating anything.
type TargetFacts struct {
	Hosted              bool
	GlobalTemplateSlugs map[string]bool
	GlobalTemplateNames map[string]bool
	// TemplateShadowsGlobal, when set, is the authoritative Hub predicate
	// checking whether a template with (name, slug) shadows a global or
	// built-in template. When nil, Plan falls back to GlobalTemplateSlugs and
	// GlobalTemplateNames.
	TemplateShadowsGlobal func(name, slug string) (bool, error)
}

// ImportRequest captures the caller's P1 import options.
type ImportRequest struct {
	DryRun         bool   `json:"dryRun,omitempty"`
	Name           string `json:"name,omitempty"`
	Slug           string `json:"slug,omitempty"`
	ExpectedDigest string `json:"expectedDigest,omitempty"`
}

// ManifestSummary is the lightweight manifest metadata echoed in ImportPlan.
type ManifestSummary struct {
	APIVersion    string `json:"apiVersion"`
	Name          string `json:"name"`
	DisplayName   string `json:"displayName,omitempty"`
	Version       string `json:"version,omitempty"`
	Description   string `json:"description,omitempty"`
	TemplateCount int    `json:"templateCount"`
}

// PlanItem describes one item in the import plan.
type PlanItem struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Slug        string `json:"slug"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	FileCount   int    `json:"fileCount,omitempty"`
}

// PlannedTemplate is one template to be created by the import executor.
type PlannedTemplate struct {
	Entry projectbundle.TemplateEntry `json:"entry"`
	Files []projectbundle.FileEntry   `json:"files"`
}

// PlanConflict describes a naming conflict on the target Hub (e.g., a bundled
// template shadowing a global template on a hosted Hub).
type PlanConflict struct {
	ItemID  string   `json:"itemId"`
	Kind    string   `json:"kind"`
	Slug    string   `json:"slug"`
	Reason  string   `json:"reason"`
	Options []string `json:"options,omitempty"`
}

// PlanViolation describes a policy or validation failure detected during planning.
type PlanViolation struct {
	ItemID  string `json:"itemId,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ImportPlan is the pure output of Plan(bundle, req, facts).
type ImportPlan struct {
	Digest     string            `json:"digest"`
	Name       string            `json:"name"`
	Slug       string            `json:"slug"`
	Manifest   ManifestSummary   `json:"manifest"`
	Readme     string            `json:"readme,omitempty"`
	Items      []PlanItem        `json:"items"`
	Templates  []PlannedTemplate `json:"-"`
	Conflicts  []PlanConflict    `json:"conflicts,omitempty"`
	Warnings   []string          `json:"warnings,omitempty"`
	Violations []PlanViolation   `json:"violations,omitempty"`
}

// Plan produces a deterministic ImportPlan from a verified Bundle, caller
// request, and TargetFacts. In Phase 1, Plan handles templates only.
func Plan(b *projectbundle.Bundle, req ImportRequest, facts TargetFacts) (*ImportPlan, error) {
	m := b.Manifest

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = strings.TrimSpace(m.Metadata.DisplayName)
	}
	if name == "" {
		name = m.Metadata.Name
	}

	slug := strings.TrimSpace(req.Slug)
	if slug == "" {
		slug = api.Slugify(name)
	}

	plan := &ImportPlan{
		Digest: b.Digest,
		Name:   name,
		Slug:   slug,
		Manifest: ManifestSummary{
			APIVersion:    m.APIVersion,
			Name:          m.Metadata.Name,
			DisplayName:   m.Metadata.DisplayName,
			Version:       m.Metadata.Version,
			Description:   m.Metadata.Description,
			TemplateCount: len(m.Templates),
		},
		Readme: b.Readme,
		Items:  make([]PlanItem, 0, len(m.Templates)),
	}

	for _, tmpl := range m.Templates {
		prefix := tmpl.Path + "/"
		var tFiles []projectbundle.FileEntry
		for _, fe := range m.Files {
			if strings.HasPrefix(fe.Path, prefix) {
				tFiles = append(tFiles, fe)
			}
		}

		itemID := "template/" + tmpl.Slug
		displayName := tmpl.Name
		if displayName == "" {
			displayName = tmpl.Slug
		}

		plan.Items = append(plan.Items, PlanItem{
			ID:          itemID,
			Kind:        "template",
			Slug:        tmpl.Slug,
			Name:        displayName,
			Description: tmpl.Description,
			FileCount:   len(tFiles),
		})
		plan.Templates = append(plan.Templates, PlannedTemplate{
			Entry: tmpl,
			Files: tFiles,
		})

		var (
			shadowsGlobal bool
			err           error
		)
		if facts.TemplateShadowsGlobal != nil {
			shadowsGlobal, err = facts.TemplateShadowsGlobal(displayName, tmpl.Slug)
			if err != nil {
				return nil, fmt.Errorf("check global template shadow for %q: %w", tmpl.Slug, err)
			}
		} else {
			shadowsGlobal = facts.GlobalTemplateSlugs[tmpl.Slug] ||
				(tmpl.Name != "" && facts.GlobalTemplateNames[tmpl.Name])
		}
		if shadowsGlobal {
			if facts.Hosted {
				plan.Conflicts = append(plan.Conflicts, PlanConflict{
					ItemID:  itemID,
					Kind:    "template",
					Slug:    tmpl.Slug,
					Reason:  fmt.Sprintf("template %q shadows a global template on this Hub", tmpl.Slug),
					Options: []string{"rename", "skip"},
				})
			} else {
				plan.Warnings = append(plan.Warnings,
					fmt.Sprintf("template %q shadows a global template; agents in this project will resolve to the project copy", tmpl.Slug))
			}
		}
	}

	return plan, nil
}
