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
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
)

func buildMaterializedURISourceBundle(t *testing.T, tmplYAML string, files map[string]string) (*projectbundle.Bundle, projectbundle.Index) {
	t.Helper()
	dir := t.TempDir()
	manifest := `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: uri-app
  version: 1.0.0
application:
  mountName: uri-app
templates:
` + tmplYAML
	if err := os.WriteFile(filepath.Join(dir, projectbundle.ManifestFilename), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, idx, err := projectbundle.ReadSourceDirWithOptions(dir, projectbundle.DefaultSourceLimits(), projectbundle.SourceReadOptions{
		MaterializedURITemplates: true,
	})
	if err != nil {
		t.Fatalf("ReadSourceDirWithOptions: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b, idx
}

func TestPlan_MaterializedURITemplate_EffectivePathAndRename(t *testing.T) {
	b, _ := buildMaterializedURISourceBundle(t, `  - slug: reviewer
    uri: gh://acme/shared/templates/reviewer@v1
`, map[string]string{
		"templates/reviewer/scion-agent.yaml": "harness: claude\n",
		"templates/reviewer/system-prompt.md": "You are a reviewer.\n",
	})

	// 1. Default plan collects materialized files and inspects acknowledgements.
	plan, err := Plan(b, ImportRequest{}, TargetFacts{Hosted: true})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.Templates) != 1 {
		t.Fatalf("Templates len = %d, want 1", len(plan.Templates))
	}
	pt := plan.Templates[0]
	if pt.Entry.EffectivePath() != "templates/reviewer" {
		t.Fatalf("EffectivePath() = %q, want templates/reviewer", pt.Entry.EffectivePath())
	}
	if len(pt.Files) != 2 {
		t.Fatalf("pt.Files len = %d, want 2: %+v", len(pt.Files), pt.Files)
	}
	// system-prompt.md is an instruction file -> must produce an acknowledgement.
	if len(plan.Acknowledgements) == 0 {
		t.Fatalf("expected executable/instruction acknowledgement for materialized URI template")
	}

	// 2. Conflict rename preserves original bundle directory in EffectivePath().
	renamed, err := Plan(b, ImportRequest{
		Resolutions: map[string]string{
			"template/reviewer": "rename:reviewer-custom",
		},
	}, TargetFacts{
		Hosted:              true,
		GlobalTemplateSlugs: map[string]bool{"reviewer": true},
	})
	if err != nil {
		t.Fatalf("Plan(rename): %v", err)
	}
	if len(renamed.Templates) != 1 {
		t.Fatalf("renamed Templates len = %d, want 1", len(renamed.Templates))
	}
	rpt := renamed.Templates[0]
	if rpt.Entry.Slug != "reviewer-custom" || rpt.OriginalSlug != "reviewer" {
		t.Fatalf("unexpected renamed slugs: Slug=%q OriginalSlug=%q", rpt.Entry.Slug, rpt.OriginalSlug)
	}
	if rpt.Entry.EffectivePath() != "templates/reviewer" {
		t.Fatalf("renamed EffectivePath() = %q, want templates/reviewer", rpt.Entry.EffectivePath())
	}
	if len(rpt.Files) != 2 {
		t.Fatalf("renamed pt.Files len = %d, want 2", len(rpt.Files))
	}
}

func TestPlanUpgrade_MaterializedURITemplate_HashDiff(t *testing.T) {
	oldB, oldIdx := buildMaterializedURISourceBundle(t, `  - slug: reviewer
    uri: gh://acme/shared/templates/reviewer@v1
`, map[string]string{
		"templates/reviewer/scion-agent.yaml": "harness: claude\n",
	})
	newB, newIdx := buildMaterializedURISourceBundle(t, `  - slug: reviewer
    uri: gh://acme/shared/templates/reviewer@v2
`, map[string]string{
		"templates/reviewer/scion-agent.yaml": "harness: gemini\n",
	})

	uPlan, err := PlanUpgrade(oldB, oldIdx, newB, newIdx, UpgradeFacts{
		TargetFacts: TargetFacts{Hosted: true},
		ExistingTemplates: []ExistingRow{
			{Slug: "reviewer", ManagedBy: "app"},
		},
	})
	if err != nil {
		t.Fatalf("PlanUpgrade: %v", err)
	}
	foundUpdate := false
	for _, ch := range uPlan.Items {
		if ch.Kind == "template" && ch.Slug == "reviewer" && ch.Op == "update" {
			foundUpdate = true
		}
	}
	if !foundUpdate {
		t.Fatalf("expected template/reviewer update change, got: %+v", uPlan.Items)
	}
}
