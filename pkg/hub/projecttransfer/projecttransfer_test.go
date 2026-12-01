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
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type fakeExportSource struct {
	project   *store.Project
	templates []store.Template
	files     map[string][]projectbundle.FileContent
}

func (f *fakeExportSource) GetProject(_ context.Context, _ string) (*store.Project, error) {
	return f.project, nil
}

func (f *fakeExportSource) ListProjectTemplates(_ context.Context, _ string) ([]store.Template, error) {
	return f.templates, nil
}

func (f *fakeExportSource) ReadTemplateFiles(_ context.Context, tmpl *store.Template) ([]projectbundle.FileContent, error) {
	if tmpl.Status != store.TemplateStatusActive {
		return nil, fmt.Errorf("unexpected ReadTemplateFiles call for non-active template %q (%s)", tmpl.Slug, tmpl.Status)
	}
	return f.files[tmpl.ID], nil
}

func TestCollector_CollectTemplatesOnly(t *testing.T) {
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	src := &fakeExportSource{
		project: &store.Project{
			ID:   "proj-1",
			Name: "Web Dev",
			Slug: "web-dev",
		},
		templates: []store.Template{
			{ID: "t2", Slug: "qa", Name: "qa", Description: "QA agent", Status: store.TemplateStatusActive},
			{ID: "t1", Slug: "coder", Name: "coder", Description: "Coder agent", Status: store.TemplateStatusActive},
			{ID: "t3", Slug: "empty", Name: "empty", Status: store.TemplateStatusActive},
			{ID: "t4", Slug: "draft", Name: "draft", Status: store.TemplateStatusPending},
		},
		files: map[string][]projectbundle.FileContent{
			"t1": {
				{Path: "scion-agent.yaml", Data: []byte("harness: claude\n"), Mode: 0o644},
			},
			"t2": {
				{Path: "scion-agent.yaml", Data: []byte("harness: gemini\n"), Mode: 0o644},
			},
		},
	}

	c := &Collector{
		ScionVersion: "v0.42.0",
		Now:          func() time.Time { return now },
	}
	res, err := c.Collect(context.Background(), src, "proj-1", nil)
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	if res.Manifest.Metadata.Name != "web-dev" {
		t.Fatalf("metadata.name = %q, want web-dev", res.Manifest.Metadata.Name)
	}
	if len(res.Manifest.Templates) != 2 {
		t.Fatalf("expected 2 non-empty active templates, got %d", len(res.Manifest.Templates))
	}
	// Sorted by slug.
	if res.Manifest.Templates[0].Slug != "coder" || res.Manifest.Templates[1].Slug != "qa" {
		t.Fatalf("templates not sorted: %+v", res.Manifest.Templates)
	}
	if len(res.Warnings) != 2 {
		t.Fatalf("expected 2 warnings (pending + empty template), got %v", res.Warnings)
	}

	// Verify the collected output writes and reads back cleanly.
	var buf bytes.Buffer
	digest, err := projectbundle.Write(&buf, res.Manifest, res.Files, projectbundle.HostedLimits())
	if err != nil {
		t.Fatalf("projectbundle.Write failed: %v", err)
	}
	b, err := projectbundle.Read(bytes.NewReader(buf.Bytes()), projectbundle.HostedLimits())
	if err != nil {
		t.Fatalf("projectbundle.Read failed: %v", err)
	}
	defer func() { _ = b.Close() }()
	if b.Digest != digest {
		t.Fatalf("digest mismatch: %s vs %s", b.Digest, digest)
	}
}

func TestPlan_HostedConflictVsWorkstationWarning(t *testing.T) {
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	m := &projectbundle.Manifest{
		Metadata: projectbundle.Metadata{
			Name:        "starter",
			DisplayName: "Starter Kit",
			ExportedAt:  &now,
		},
		Templates: []projectbundle.TemplateEntry{
			{Slug: "default", Name: "default", Path: "templates/default"},
		},
	}
	files := []projectbundle.FileContent{
		{Path: "templates/default/scion-agent.yaml", Data: []byte("harness: claude\n"), Mode: 0o644},
	}
	var buf bytes.Buffer
	if _, err := projectbundle.Write(&buf, m, files, projectbundle.HostedLimits()); err != nil {
		t.Fatalf("Write: %v", err)
	}
	b, err := projectbundle.Read(bytes.NewReader(buf.Bytes()), projectbundle.HostedLimits())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	defer func() { _ = b.Close() }()

	facts := TargetFacts{
		Hosted:              true,
		GlobalTemplateSlugs: map[string]bool{"default": true},
	}
	hostedPlan, err := Plan(b, ImportRequest{}, facts)
	if err != nil {
		t.Fatalf("Plan (hosted): %v", err)
	}
	if hostedPlan.Name != "Starter Kit" || hostedPlan.Slug != "starter-kit" {
		t.Fatalf("unexpected resolved name/slug: %q / %q", hostedPlan.Name, hostedPlan.Slug)
	}
	if len(hostedPlan.Conflicts) != 1 || hostedPlan.Conflicts[0].ItemID != "template/default" {
		t.Fatalf("expected 1 hosted conflict for template/default, got %+v", hostedPlan.Conflicts)
	}

	facts.Hosted = false
	localPlan, err := Plan(b, ImportRequest{Name: "My Copy", Slug: "my-copy"}, facts)
	if err != nil {
		t.Fatalf("Plan (workstation): %v", err)
	}
	if localPlan.Name != "My Copy" || localPlan.Slug != "my-copy" {
		t.Fatalf("unexpected overridden name/slug: %q / %q", localPlan.Name, localPlan.Slug)
	}
	if len(localPlan.Conflicts) != 0 {
		t.Fatalf("expected 0 conflicts in workstation mode, got %+v", localPlan.Conflicts)
	}
	if len(localPlan.Warnings) != 1 {
		t.Fatalf("expected 1 shadow warning in workstation mode, got %v", localPlan.Warnings)
	}
}

func TestProjectSettingPortability_Invariants(t *testing.T) {
	if len(ProjectSettingPortability) != 25 {
		t.Fatalf("expected 25 classified project setting keys, got %d", len(ProjectSettingPortability))
	}
	seenAPI := make(map[string]string)
	for key, sp := range ProjectSettingPortability {
		if sp.AnnotationKey != key {
			t.Errorf("key %q has mismatched AnnotationKey %q", key, sp.AnnotationKey)
		}
		if sp.Portable {
			if sp.APIKey == "" {
				t.Errorf("portable key %q missing APIKey", key)
			}
			if prev, dup := seenAPI[sp.APIKey]; dup {
				t.Errorf("duplicate APIKey %q on %q and %q", sp.APIKey, prev, key)
			}
			seenAPI[sp.APIKey] = key
		} else if sp.Reason == "" {
			t.Errorf("non-portable key %q missing Reason", key)
		}
	}
}
