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
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type fakeExportSource struct {
	project        *store.Project
	templates      []store.Template
	files          map[string][]projectbundle.FileContent
	harnessConfigs []store.HarnessConfig
	hcFiles        map[string][]projectbundle.FileContent
	skills         []store.Skill
	skillVersions  map[string][]store.SkillVersion
	skillFiles     map[string][]projectbundle.FileContent
	injections     []store.SkillInjection
	envVars        []store.EnvVar
	secrets        []store.Secret
	activeHook     *store.ProjectPreStartHook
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

func (f *fakeExportSource) ListProjectHarnessConfigs(_ context.Context, _ string) ([]store.HarnessConfig, error) {
	return f.harnessConfigs, nil
}

func (f *fakeExportSource) ReadHarnessConfigFiles(_ context.Context, hc *store.HarnessConfig) ([]projectbundle.FileContent, error) {
	return f.hcFiles[hc.ID], nil
}

func (f *fakeExportSource) ListProjectSkills(_ context.Context, _ string) ([]store.Skill, error) {
	return f.skills, nil
}

func (f *fakeExportSource) ListSkillVersions(_ context.Context, skillID string) ([]store.SkillVersion, error) {
	return f.skillVersions[skillID], nil
}

func (f *fakeExportSource) ReadSkillVersionFiles(_ context.Context, skill *store.Skill, ver *store.SkillVersion) ([]projectbundle.FileContent, error) {
	return f.skillFiles[skill.ID+"/"+ver.Version], nil
}

func (f *fakeExportSource) ListProjectSkillInjections(_ context.Context, _ string) ([]store.SkillInjection, error) {
	return f.injections, nil
}

func (f *fakeExportSource) ListProjectEnvVars(_ context.Context, _ string) ([]store.EnvVar, error) {
	return f.envVars, nil
}

func (f *fakeExportSource) ListProjectSecrets(_ context.Context, _ string) ([]store.Secret, error) {
	return f.secrets, nil
}

func (f *fakeExportSource) GetActiveProjectPreStartHook(_ context.Context, _ string) (*store.ProjectPreStartHook, error) {
	if f.activeHook == nil {
		return nil, store.ErrNotFound
	}
	return f.activeHook, nil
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
	if len(ProjectSettingPortability) != 28 {
		t.Fatalf("expected 28 classified project setting keys, got %d", len(ProjectSettingPortability))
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

func TestCollector_FullV1Matrix(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	src := &fakeExportSource{
		project: &store.Project{
			ID:        "proj-1",
			Name:      "Full Matrix",
			Slug:      "full-matrix",
			GitRemote: "https://user:supersecretpass@github.com/example/app.git",
			SharedDirs: []api.SharedDir{
				{Name: "assets", ReadOnly: true},
			},
			Labels: map[string]string{
				"team":                   "platform",
				"scion.io/template":      "true",
				store.LabelWorkspaceMode: "linked",
				store.LabelProjectOrigin: store.ProjectOriginHub,
				store.LabelDefaultBranch: "develop",
				store.LabelCloneURL:      "https://github.com/example/app.git",
			},
			Annotations: map[string]string{
				"scion.io/default-template":                        "global-base",
				"scion.io/default-harness-config":                  "custom-hc",
				"scion.io/default-model":                           "large",
				"scion.io/default-max-turns":                       "150",
				"scion.io/telemetry-enabled":                       "true",
				"scion.io/active-profile":                          "vertex",
				"scion.io/default-gcp-identity-service-account-id": "sa-secret-id",
			},
		},
		templates: []store.Template{
			{
				ID:     "t1",
				Slug:   "coder",
				Name:   "coder",
				Status: store.TemplateStatusActive,
				AgentConfig: &api.ScionConfig{
					Secrets: []api.RequiredSecret{
						{Key: "TMPL_SECRET", Type: "environment", Description: "From template"},
					},
				},
			},
		},
		files: map[string][]projectbundle.FileContent{
			"t1": {{Path: "scion-agent.yaml", Data: []byte("harness: claude\n"), Mode: 0o644}},
		},
		harnessConfigs: []store.HarnessConfig{
			{ID: "hc1", Slug: "custom-hc", Name: "custom-hc", Status: store.HarnessConfigStatusActive},
		},
		hcFiles: map[string][]projectbundle.FileContent{
			"hc1": {{Path: "config.yaml", Data: []byte("harness: claude\n"), Mode: 0o644}},
		},
		skills: []store.Skill{
			{ID: "sk1", Slug: "lint-helper", Name: "lint-helper", Tags: []string{"lint"}},
		},
		skillVersions: map[string][]store.SkillVersion{
			"sk1": {
				{ID: "v1", SkillID: "sk1", Version: "1.0.0", Status: store.SkillVersionStatusPublished},
				{ID: "v2", SkillID: "sk1", Version: "1.2.0", Status: store.SkillVersionStatusPublished},
				{ID: "v3", SkillID: "sk1", Version: "2.0.0", Status: store.SkillVersionStatusDraft},
				{ID: "v4", SkillID: "sk1", Version: "1.5.0", Status: store.SkillVersionStatusDeprecated},
			},
		},
		skillFiles: map[string][]projectbundle.FileContent{
			"sk1/1.2.0": {{Path: "SKILL.md", Data: []byte("# Lint 1.2.0\n"), Mode: 0o644}},
		},
		injections: []store.SkillInjection{
			{SkillURI: "skill://project/proj-1/lint-helper@1.2.0", SkillAs: "lint", SortOrder: 0},
			{SkillURI: "skill://project/other-proj/private@1.0.0", SortOrder: 1},
			{SkillURI: "skill://user/u1/personal@1.0.0", SortOrder: 2},
			{SkillURI: "skill://scion/global/scion@^1.0", Optional: true, SortOrder: 3},
		},
		envVars: []store.EnvVar{
			{Key: "LOG_LEVEL", Value: "info", InjectionMode: "always"},
			{Key: "API_SECRET", Value: "NEVER_EXPORT_ME", Sensitive: true, Description: "Sensitive val"},
			{Key: "ENV_SECRET", Value: "NEVER_EXPORT_ME_2", Secret: true, Description: "Secret env"},
			{Key: "SCION_INTERNAL", Value: "skip", InjectionMode: "always"},
		},
		secrets: []store.Secret{
			{Key: "DEPLOY_KEY", SecretType: store.SecretTypeFile, Target: "~/.ssh/id_ed25519", Description: "SSH key", EncryptedValue: "CANARY_ENC"},
			{Key: "INTERNAL_KEY", SecretType: store.SecretTypeInternal, EncryptedValue: "CANARY_INTERNAL"},
		},
		activeHook: &store.ProjectPreStartHook{
			ID:     "hook-1",
			Slug:   "setup",
			Name:   "Setup",
			Script: "#!/bin/sh\necho hi\n",
			Status: store.ProjectPreStartHookStatusActive,
		},
	}

	c := &Collector{ScionVersion: "v0.42.0", Now: func() time.Time { return now }}
	res, err := c.Collect(context.Background(), src, "proj-1", &ExportMetadataOverride{
		Integrations: []string{"slack"},
	})
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	m := res.Manifest
	if m.Project == nil || m.Project.Workspace == nil || m.Project.Workspace.Mode != "unspecified" {
		t.Fatalf("expected linked workspace mode to become unspecified, got %+v", m.Project)
	}
	if m.Project.Workspace.GitRemote != "https://github.com/example/app.git" {
		t.Fatalf("expected sanitized gitRemote without creds, got %q", m.Project.Workspace.GitRemote)
	}
	if m.Project.Labels["team"] != "platform" || len(m.Project.Labels) != 1 {
		t.Fatalf("expected only custom label team=platform, got %+v", m.Project.Labels)
	}
	if len(m.Skills) != 1 || len(m.Skills[0].Versions) != 1 || m.Skills[0].Versions[0].Version != "1.2.0" {
		t.Fatalf("expected latest published non-deprecated skill version 1.2.0, got %+v", m.Skills)
	}
	if len(m.SkillInjections) != 2 || m.SkillInjections[0].URI != "skill://project/lint-helper@1.2.0" || m.SkillInjections[1].URI != "skill://scion/global/scion@^1.0" {
		t.Fatalf("unexpected skillInjections: %+v", m.SkillInjections)
	}
	if len(m.EnvVars) != 2 || m.EnvVars[0].Key != "API_SECRET" || m.EnvVars[0].Value != "" || !m.EnvVars[0].Sensitive || m.EnvVars[1].Key != "LOG_LEVEL" || m.EnvVars[1].Value != "info" {
		t.Fatalf("unexpected envVars: %+v", m.EnvVars)
	}
	if len(m.RequiredSecrets) != 3 {
		t.Fatalf("expected 3 required secrets (DEPLOY_KEY, ENV_SECRET, TMPL_SECRET), got %+v", m.RequiredSecrets)
	}
	if _, hasNonPortable := m.Settings["defaultGcpIdentityServiceAccountId"]; hasNonPortable {
		t.Fatalf("non-portable setting leaked into manifest: %+v", m.Settings)
	}
	if m.Requirements == nil || len(m.Requirements.GlobalTemplates) != 1 || m.Requirements.GlobalTemplates[0] != "global-base" ||
		len(m.Requirements.Profiles) != 1 || m.Requirements.Profiles[0] != "vertex" ||
		len(m.Requirements.Skills) != 1 || len(m.Requirements.Integrations) != 1 {
		t.Fatalf("unexpected requirements: %+v", m.Requirements)
	}
	// Ensure Write + Read + Plan succeed cleanly.
	var buf bytes.Buffer
	if _, err := projectbundle.Write(&buf, res.Manifest, res.Files, projectbundle.HostedLimits()); err != nil {
		t.Fatalf("Write: %v", err)
	}
	b, err := projectbundle.Read(bytes.NewReader(buf.Bytes()), projectbundle.HostedLimits())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	defer func() { _ = b.Close() }()

	plan, err := Plan(b, ImportRequest{}, TargetFacts{
		Hosted:                   true,
		GlobalHarnessConfigSlugs: map[string]bool{"custom-hc": true},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.Conflicts) != 1 || plan.Conflicts[0].ItemID != "harness-config/custom-hc" {
		t.Fatalf("expected HC global-shadow conflict, got %+v", plan.Conflicts)
	}
	var sawHookAck, sawSkillAck bool
	for _, ack := range plan.Acknowledgements {
		if ack.Kind == "pre_start_hook" && ack.Script == "#!/bin/sh\necho hi\n" {
			sawHookAck = true
		}
		if ack.Kind == "skill" && ack.ItemID == "skill/lint-helper" {
			sawSkillAck = true
		}
	}
	if !sawHookAck || !sawSkillAck {
		t.Fatalf("expected pre_start_hook and skill acknowledgements, got %+v", plan.Acknowledgements)
	}
	if len(plan.Checklist) != 5 {
		t.Fatalf("expected 5 checklist items (1 sensitive env + 3 required secrets + 1 unmet globalTemplate requirement), got %+v", plan.Checklist)
	}
}

func TestCollector_SkillInjectionSanitizationAndGitHubWarning(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	src := &fakeExportSource{
		project: &store.Project{ID: "proj-1", Name: "Skill URIs", Slug: "skill-uris"},
		injections: []store.SkillInjection{
			{SkillURI: "gh://o/r/s@v1?token=GH_TOK", SortOrder: 0},
			{SkillURI: "skill://alice:SUPER_SECRET_PASS@registry.example.com/global/helper@1.0.0", SortOrder: 1},
		},
	}

	c := &Collector{ScionVersion: "v0.42.0", Now: func() time.Time { return now }}
	res, err := c.Collect(context.Background(), src, "proj-1", nil)
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	// gh:// injection must be omitted with an accurate warning that does NOT echo GH_TOK.
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "GitHub skill source") {
		t.Fatalf("expected accurate GitHub skill source warning, got %v", res.Warnings)
	}
	if strings.Contains(res.Warnings[0], "GH_TOK") {
		t.Fatalf("warning must not echo token query parameter: %q", res.Warnings[0])
	}

	// External skill:// URI must have authority userinfo stripped.
	if len(res.Manifest.SkillInjections) != 1 {
		t.Fatalf("expected 1 skill injection, got %+v", res.Manifest.SkillInjections)
	}
	gotURI := res.Manifest.SkillInjections[0].URI
	wantURI := "skill://registry.example.com/global/helper@1.0.0"
	if gotURI != wantURI {
		t.Fatalf("expected userinfo-stripped URI %q, got %q", wantURI, gotURI)
	}
}

func TestCollector_PinnedSkillInjections_R2(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	src := &fakeExportSource{
		project: &store.Project{ID: "proj-1", Name: "Pinned Skills", Slug: "pinned-skills"},
		skills: []store.Skill{
			{ID: "sk-exact", Slug: "exact-skill", Name: "exact-skill"},
			{ID: "sk-range", Slug: "range-skill", Name: "range-skill"},
			{ID: "sk-draft", Slug: "draft-only", Name: "draft-only"},
		},
		skillVersions: map[string][]store.SkillVersion{
			"sk-exact": {
				{ID: "e1", SkillID: "sk-exact", Version: "1.0.0", Status: store.SkillVersionStatusPublished},
				{ID: "e2", SkillID: "sk-exact", Version: "1.2.0", Status: store.SkillVersionStatusPublished},
			},
			"sk-range": {
				{ID: "r1", SkillID: "sk-range", Version: "1.0.0", Status: store.SkillVersionStatusPublished},
				{ID: "r2", SkillID: "sk-range", Version: "1.2.0", Status: store.SkillVersionStatusPublished},
				{ID: "r3", SkillID: "sk-range", Version: "2.0.0", Status: store.SkillVersionStatusPublished},
			},
			"sk-draft": {
				{ID: "d1", SkillID: "sk-draft", Version: "1.0.0", Status: store.SkillVersionStatusDraft},
			},
		},
		skillFiles: map[string][]projectbundle.FileContent{
			"sk-exact/1.0.0": {{Path: "SKILL.md", Data: []byte("# Exact 1.0.0\n"), Mode: 0o644}},
			"sk-exact/1.2.0": {{Path: "SKILL.md", Data: []byte("# Exact 1.2.0\n"), Mode: 0o644}},
			"sk-range/1.2.0": {{Path: "SKILL.md", Data: []byte("# Range 1.2.0\n"), Mode: 0o644}},
			"sk-range/2.0.0": {{Path: "SKILL.md", Data: []byte("# Range 2.0.0\n"), Mode: 0o644}},
		},
		injections: []store.SkillInjection{
			{SkillURI: "skill://project/proj-1/exact-skill@1.0.0", SortOrder: 0},
			{SkillURI: "skill://project/proj-1/range-skill@^1.0", SortOrder: 1},
			{SkillURI: "skill://project/proj-1/draft-only@1.0.0", SortOrder: 2},
		},
	}

	c := &Collector{ScionVersion: "v0.42.0", Now: func() time.Time { return now }}
	res, err := c.Collect(context.Background(), src, "proj-1", nil)
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	// Expect exact-skill to export BOTH 1.0.0 (pinned) and 1.2.0 (latest),
	// range-skill to export BOTH 1.2.0 (matches ^1.0) and 2.0.0 (latest),
	// and draft-only to be omitted with warnings.
	if len(res.Manifest.Skills) != 2 {
		t.Fatalf("expected 2 exported skills, got %+v", res.Manifest.Skills)
	}
	bySlug := map[string][]string{}
	for _, sk := range res.Manifest.Skills {
		for _, v := range sk.Versions {
			bySlug[sk.Slug] = append(bySlug[sk.Slug], v.Version)
		}
	}
	if got := strings.Join(bySlug["exact-skill"], ","); got != "1.0.0,1.2.0" {
		t.Fatalf("exact-skill versions = %q, want 1.0.0,1.2.0", got)
	}
	if got := strings.Join(bySlug["range-skill"], ","); got != "1.2.0,2.0.0" {
		t.Fatalf("range-skill versions = %q, want 1.2.0,2.0.0", got)
	}

	// Verify collector warned about draft-only.
	joinedWarn := strings.Join(res.Warnings, "\n")
	if !strings.Contains(joinedWarn, "draft-only") {
		t.Fatalf("expected collector warning for draft-only skill injection, got %v", res.Warnings)
	}

	// Write, read, and Plan: exact-skill and range-skill resolve cleanly; draft-only warns in Plan.
	var buf bytes.Buffer
	if _, err := projectbundle.Write(&buf, res.Manifest, res.Files, projectbundle.HostedLimits()); err != nil {
		t.Fatalf("Write: %v", err)
	}
	b, err := projectbundle.Read(bytes.NewReader(buf.Bytes()), projectbundle.HostedLimits())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	defer func() { _ = b.Close() }()

	plan, err := Plan(b, ImportRequest{}, TargetFacts{Hosted: true})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "draft-only") {
		t.Fatalf("expected exactly 1 Plan warning (for draft-only), got %v", plan.Warnings)
	}
}

func TestCollector_InvalidAggregatedSecretWarnedNotFatal(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	src := &fakeExportSource{
		project: &store.Project{ID: "proj-1", Name: "Bad Secret", Slug: "bad-secret"},
		templates: []store.Template{
			{
				ID:     "t1",
				Slug:   "coder",
				Name:   "coder",
				Status: store.TemplateStatusActive,
				AgentConfig: &api.ScionConfig{
					Secrets: []api.RequiredSecret{
						{Key: "BAD_FILE_SECRET", Type: "file", Target: "relative/not-allowed"},
						{Key: "GOOD_SECRET", Type: "environment"},
					},
				},
			},
		},
		files: map[string][]projectbundle.FileContent{
			"t1": {{Path: "scion-agent.yaml", Data: []byte("harness: claude\n"), Mode: 0o644}},
		},
	}

	c := &Collector{ScionVersion: "v0.42.0", Now: func() time.Time { return now }}
	res, err := c.Collect(context.Background(), src, "proj-1", nil)
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}
	if len(res.Manifest.RequiredSecrets) != 1 || res.Manifest.RequiredSecrets[0].Key != "GOOD_SECRET" {
		t.Fatalf("expected only GOOD_SECRET, got %+v", res.Manifest.RequiredSecrets)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "BAD_FILE_SECRET") {
		t.Fatalf("expected warning for BAD_FILE_SECRET, got %v", res.Warnings)
	}
	var buf bytes.Buffer
	if _, err := projectbundle.Write(&buf, res.Manifest, res.Files, projectbundle.HostedLimits()); err != nil {
		t.Fatalf("Write must succeed after dropping invalid aggregated secret: %v", err)
	}
}

func TestCollector_NonConformingEnvKeyWarnedNotFatal(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	src := &fakeExportSource{
		project: &store.Project{ID: "proj-1", Name: "Bad Env Key", Slug: "bad-env-key"},
		envVars: []store.EnvVar{
			{Key: "my-var", Value: "val"},
			{Key: "GOOD_KEY", Value: "ok"},
		},
	}

	c := &Collector{ScionVersion: "v0.42.0", Now: func() time.Time { return now }}
	res, err := c.Collect(context.Background(), src, "proj-1", nil)
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}
	if len(res.Manifest.EnvVars) != 1 || res.Manifest.EnvVars[0].Key != "GOOD_KEY" {
		t.Fatalf("expected only GOOD_KEY, got %+v", res.Manifest.EnvVars)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "my-var") {
		t.Fatalf("expected warning for my-var, got %v", res.Warnings)
	}
	var buf bytes.Buffer
	if _, err := projectbundle.Write(&buf, res.Manifest, res.Files, projectbundle.HostedLimits()); err != nil {
		t.Fatalf("Write must succeed after omitting non-conforming env key: %v", err)
	}
}

func TestStripSkillURIUserinfo(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "legitimate_skill_uri",
			in:   "skill://project/my-skill",
			want: "skill://project/my-skill",
		},
		{
			name: "legitimate_skill_uri_with_version",
			in:   "skill://project/my-skill@1.2.3",
			want: "skill://project/my-skill@1.2.3",
		},
		{
			name: "legitimate_skill_uri_with_caret_constraint",
			in:   "skill://scion/global/scion@^1.0",
			want: "skill://scion/global/scion@^1.0",
		},
		{
			name: "legitimate_skill_uri_with_latest",
			in:   "skill://project/my-skill@latest",
			want: "skill://project/my-skill@latest",
		},
		{
			name: "legitimate_skill_uri_with_v_prefix_semver",
			in:   "skill://project/my-skill@v1.2.3",
			want: "skill://project/my-skill@v1.2.3",
		},
		{
			name: "legitimate_skill_uri_with_tilde_constraint",
			in:   "skill://project/my-skill@~1.2",
			want: "skill://project/my-skill@~1.2",
		},
		{
			name: "legitimate_skill_uri_with_range_constraint",
			in:   "skill://project/my-skill@>=1.0.0",
			want: "skill://project/my-skill@>=1.0.0",
		},
		{
			name: "legitimate_skill_uri_with_content_hash",
			in:   "skill://scion/global/my-skill@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			want: "skill://scion/global/my-skill@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
		{
			name: "legitimate_project_skill_uri_with_content_hash",
			in:   "skill://project/proj-1/my-skill@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			want: "skill://project/proj-1/my-skill@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
		{
			name: "userinfo_stripped_with_content_hash",
			in:   "skill://alice:FAKE_PASS_99@registry.example.com/global/my-skill@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			want: "skill://registry.example.com/global/my-skill@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
		{
			name: "empty_registry_without_version",
			in:   "skill:///global/scion",
			want: "skill:///global/scion",
		},
		{
			name: "empty_registry_with_version",
			in:   "skill:///global/scion@^1.0",
			want: "skill:///global/scion@^1.0",
		},
		{
			name: "empty_registry_project_with_version",
			in:   "skill:///project/proj-1/my-skill@1.0.0",
			want: "skill:///project/proj-1/my-skill@1.0.0",
		},
		{
			name: "empty_registry_with_content_hash",
			in:   "skill:///global/my-skill@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			want: "skill:///global/my-skill@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
		{
			name: "empty_skill_scheme_rejected",
			in:   "skill://",
			want: "",
		},
		{
			name: "empty_skill_scheme_with_query_rejected",
			in:   "skill://?token=FAKE_TOK",
			want: "",
		},
		{
			name: "empty_host_with_userinfo_rejected",
			in:   "skill://alice:FAKE_PASS_99@/global/scion@^1.0",
			want: "",
		},
		{
			name: "empty_registry_userinfo_path_segment_rejected",
			in:   "skill:///alice:FAKE_PASS_99@example.com/my-skill",
			want: "",
		},
		{
			name: "empty_registry_userinfo_path_segment_with_version_rejected",
			in:   "skill:///alice:FAKE_PASS_99@example.com/my-skill@1.0.0",
			want: "",
		},
		{
			name: "empty_registry_token_path_segment_rejected",
			in:   "skill:///FAKE_TOKEN_99@example.com",
			want: "",
		},
		{
			name: "empty_registry_hostname_suffix_rejected",
			in:   "skill:///my-skill@vault.example.com",
			want: "",
		},
		{
			name: "sha256_non_hex_hostname_rejected",
			in:   "skill://user:8443/my-skill@sha256:vault.example.com",
			want: "",
		},
		{
			name: "sha256_non_hex_same_length_rejected",
			in:   "skill://user:8443/my-skill@sha256:g123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			want: "",
		},
		{
			name: "sha256_uppercase_hex_rejected",
			in:   "skill://user:8443/my-skill@sha256:0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef",
			want: "",
		},
		{
			name: "sha256_short_hex_rejected",
			in:   "skill://user:8443/my-skill@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcde",
			want: "",
		},
		{
			name: "sha256_long_hex_rejected",
			in:   "skill://user:8443/my-skill@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0",
			want: "",
		},
		{
			name: "sha256_invalid_skill_name_rejected",
			in:   "skill://user:8443/FAKE_SECRET_99@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			want: "",
		},
		{
			name: "sha256_in_userinfo_stripped",
			in:   "skill://sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef@registry.example.com/global/my-skill",
			want: "skill://registry.example.com/global/my-skill",
		},
		{
			name: "sha256_in_userinfo_with_content_hash_pin",
			in:   "skill://sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef@registry.example.com/global/my-skill@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
			want: "skill://registry.example.com/global/my-skill@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
		},
		{
			name: "sha256_in_password_stripped",
			in:   "skill://alice:sha256:FAKE_PASS_99@registry.example.com/global/my-skill",
			want: "skill://registry.example.com/global/my-skill",
		},
		{
			name: "userinfo_stripped_with_version",
			in:   "skill://alice:FAKE_PASS_99@registry.example.com/global/helper@1.0.0",
			want: "skill://registry.example.com/global/helper@1.0.0",
		},
		{
			name: "uppercase_scheme_userinfo_stripped",
			in:   "SKILL://alice:FAKE_PASS_99@scope/name",
			want: "skill://scope/name",
		},
		{
			name: "bare_token_userinfo_stripped",
			in:   "skill://FAKE_TOKEN_99@scope/name",
			want: "skill://scope/name",
		},
		{
			name: "query_and_fragment_stripped",
			in:   "skill://scope/name?token=FAKE_TOK#frag",
			want: "skill://scope/name",
		},
		{
			name: "ipv6_host_and_port",
			in:   "skill://alice:FAKE_PASS@[::1]:8443/global/helper@1.0.0",
			want: "skill://[::1]:8443/global/helper@1.0.0",
		},
		{
			name: "slash_in_password_rejected",
			in:   "skill://alice:FAKE/PASS_99@scope/name",
			want: "",
		},
		{
			name: "at_and_slash_in_password_rejected",
			in:   "skill://alice:FAKE@ss/PASS_99@scope/name",
			want: "",
		},
		{
			name: "port_path_before_at_rejected",
			in:   "skill://user:8443/FAKE_SECRET_99@scope/name",
			want: "",
		},
		{
			name: "port_path_before_non_version_at_rejected",
			in:   "skill://user:8443/FAKE_SECRET_99@scope",
			want: "",
		},
		{
			name: "ipv4_suffix_rejected",
			in:   "skill://user:8443/FAKE_SECRET_99@10.0.0.1",
			want: "",
		},
		{
			name: "ipv4_suffix_alice_rejected",
			in:   "skill://alice:8443/FAKE_SECRET_99@10.0.0.1",
			want: "",
		},
		{
			name: "ipv4_suffix_after_valid_name_rejected",
			in:   "skill://user:8443/my-skill@10.0.0.1",
			want: "",
		},
		{
			name: "v_prefixed_hostname_suffix_rejected",
			in:   "skill://user:8443/FAKE_SECRET_99@vault.example.com",
			want: "",
		},
		{
			name: "v_prefixed_hostname_alice_rejected",
			in:   "skill://alice:8443/FAKE_SECRET_99@vault.example.com",
			want: "",
		},
		{
			name: "v_prefixed_hostname_token_path_rejected",
			in:   "skill://my-token/my-secret@vault.example.com",
			want: "",
		},
		{
			name: "v_prefixed_hostname_after_valid_name_rejected",
			in:   "skill://user:8443/my-skill@vault.example.com",
			want: "",
		},
		{
			name: "v_digit_hostname_suffix_rejected",
			in:   "skill://user:8443/my-skill@v1.example.com",
			want: "",
		},
		{
			name: "digit_prefixed_hostname_suffix_rejected",
			in:   "skill://user:8443/my-skill@1.example.com",
			want: "",
		},
		{
			name: "digit_prefixed_word_hostname_suffix_rejected",
			in:   "skill://alice:8443/FAKE_SECRET_99@1password.example.com",
			want: "",
		},
		{
			name: "numeric_label_hostname_suffix_rejected",
			in:   "skill://user:8443/my-skill@123host.example.com",
			want: "",
		},
		{
			name: "caret_hostname_suffix_rejected",
			in:   "skill://user:8443/my-skill@^host.example.com",
			want: "",
		},
		{
			name: "invalid_skill_name_with_semver_suffix_rejected",
			in:   "skill://user:8443/FAKE_SECRET_99@1.0.0",
			want: "",
		},
		{
			name: "question_mark_in_password_rejected",
			in:   "skill://alice:FAKE?PASS_99@scope/name",
			want: "",
		},
		{
			name: "malformed_skill_uri_rejected",
			in:   "skill://alice:FAKE_PASS@scope:badport/name",
			want: "",
		},
		{
			name: "other_scheme_userinfo_stripped",
			in:   "https://alice:FAKE_PASS@example.com/skills/one?token=FAKE",
			want: "https://example.com/skills/one",
		},
		{
			name: "protocol_relative_userinfo_stripped",
			in:   "//alice:FAKE_PASS_99@example.com/skill",
			want: "//example.com/skill",
		},
		{
			name: "protocol_relative_slash_in_password_rejected",
			in:   "//alice:FAKE/PASS_99@example.com/skill",
			want: "",
		},
		{
			name: "protocol_relative_invalid_port_rejected",
			in:   "//alice:FAKE_PASS_99@example.com:badport/skill",
			want: "",
		},
		{
			name: "scheme_less_user_pass_host_rejected",
			in:   "alice:FAKE_PASS_99@example.com",
			want: "",
		},
		{
			name: "scheme_less_user_pass_short_host_rejected",
			in:   "alice:FAKE_PASS_99@host",
			want: "",
		},
		{
			name: "scheme_less_user_pass_host_path_rejected",
			in:   "alice:FAKE_PASS_99@example.com/skill",
			want: "",
		},
		{
			name: "scheme_less_token_host_rejected",
			in:   "FAKE_TOKEN_99@example.com",
			want: "",
		},
		{
			name: "scheme_less_scp_style_rejected",
			in:   "git@github.com:org/repo.git",
			want: "",
		},
		{
			name: "bare_name_preserved",
			in:   "my-skill",
			want: "my-skill",
		},
		{
			name: "bare_name_query_and_fragment_stripped",
			in:   "my-skill?token=FAKE_TOK#frag",
			want: "my-skill",
		},
		{
			name: "scheme_less_control_char_rejected",
			in:   "my-skill\x00",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripSkillURIUserinfo(tc.in); got != tc.want {
				t.Errorf("stripSkillURIUserinfo(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRewriteSkillInjectionForExport_OmitsUserinfoFromWarnings(t *testing.T) {
	proj := &store.Project{ID: "proj-1", Slug: "my-project"}
	cases := []struct {
		name   string
		rawURI string
		marker string
	}{
		{
			name:   "protocol_relative_userinfo",
			rawURI: "//alice:FAKE_PASS_99@example.com/skill",
			marker: "FAKE_PASS_99",
		},
		{
			name:   "scheme_less_user_pass_host",
			rawURI: "alice:FAKE_PASS_99@example.com",
			marker: "FAKE_PASS_99",
		},
		{
			name:   "scheme_less_user_pass_short_host",
			rawURI: "alice:FAKE_PASS_99@host",
			marker: "FAKE_PASS_99",
		},
		{
			name:   "scheme_less_user_pass_host_path",
			rawURI: "alice:FAKE_PASS_99@example.com/skill",
			marker: "FAKE_PASS_99",
		},
		{
			name:   "scheme_less_token_host",
			rawURI: "FAKE_TOKEN_99@example.com",
			marker: "FAKE_TOKEN_99",
		},
		{
			name:   "skill_uri_ipv4_suffix",
			rawURI: "skill://user:8443/FAKE_SECRET_99@10.0.0.1",
			marker: "FAKE_SECRET_99",
		},
		{
			name:   "skill_uri_ipv4_suffix_alice",
			rawURI: "skill://alice:8443/FAKE_SECRET_99@10.0.0.1",
			marker: "FAKE_SECRET_99",
		},
		{
			name:   "skill_uri_hostname_suffix",
			rawURI: "skill://user:8443/FAKE_SECRET_99@vault.example.com",
			marker: "FAKE_SECRET_99",
		},
		{
			name:   "skill_uri_hostname_suffix_alice",
			rawURI: "skill://alice:8443/FAKE_SECRET_99@vault.example.com",
			marker: "FAKE_SECRET_99",
		},
		{
			name:   "skill_uri_hostname_suffix_kebab_token_path",
			rawURI: "skill://my-token/my-secret@vault.example.com",
			marker: "my-secret",
		},
		{
			name:   "skill_uri_digit_hostname_suffix",
			rawURI: "skill://alice:8443/FAKE_SECRET_99@1password.example.com",
			marker: "FAKE_SECRET_99",
		},
		{
			name:   "skill_uri_sha256_non_hex_suffix",
			rawURI: "skill://user:8443/my-skill@sha256:vault.example.com",
			marker: "vault.example.com",
		},
		{
			name:   "skill_uri_sha256_short_hex_suffix",
			rawURI: "skill://user:8443/my-skill@sha256:0123456789abcdef",
			marker: "0123456789abcdef",
		},
		{
			name:   "skill_uri_sha256_invalid_skill_name",
			rawURI: "skill://user:8443/FAKE_SECRET_99@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			marker: "FAKE_SECRET_99",
		},
		{
			name:   "empty_host_with_userinfo",
			rawURI: "skill://alice:FAKE_PASS_99@/global/scion@^1.0",
			marker: "FAKE_PASS_99",
		},
		{
			name:   "empty_registry_userinfo_path_segment",
			rawURI: "skill:///alice:FAKE_PASS_99@example.com/my-skill",
			marker: "FAKE_PASS_99",
		},
		{
			name:   "empty_registry_userinfo_path_segment_with_version",
			rawURI: "skill:///alice:FAKE_PASS_99@example.com/my-skill@1.0.0",
			marker: "FAKE_PASS_99",
		},
		{
			name:   "empty_registry_token_path_segment",
			rawURI: "skill:///FAKE_TOKEN_99@example.com",
			marker: "FAKE_TOKEN_99",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rewritten, external, warning := rewriteSkillInjectionForExport(tc.rawURI, proj)
			if rewritten != "" || external {
				t.Errorf("rewriteSkillInjectionForExport(%q) = (%q, %v, %q), want omitted (empty, false)", tc.rawURI, rewritten, external, warning)
			}
			if strings.Contains(rewritten, tc.marker) {
				t.Errorf("rewritten URI %q contains marker %q", rewritten, tc.marker)
			}
			if strings.Contains(warning, tc.marker) {
				t.Errorf("warning %q contains marker %q", warning, tc.marker)
			}
		})
	}
}

func TestRewriteSkillInjectionForExport_PreservesContentHashAndEmptyRegistry(t *testing.T) {
	proj := &store.Project{ID: "proj-1", Slug: "my-project"}
	const (
		hashA = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		hashB = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	)
	cases := []struct {
		name          string
		rawURI        string
		wantRewritten string
		wantExternal  bool
		absentMarker  string
	}{
		{
			name:          "global_content_hash_pin",
			rawURI:        "skill://scion/global/my-skill@" + hashA,
			wantRewritten: "skill://scion/global/my-skill@" + hashA,
			wantExternal:  true,
		},
		{
			name:          "project_content_hash_pin",
			rawURI:        "skill://project/proj-1/my-skill@" + hashA,
			wantRewritten: "skill://project/my-skill@" + hashA,
			wantExternal:  false,
		},
		{
			name:          "empty_registry_global_no_version",
			rawURI:        "skill:///global/scion",
			wantRewritten: "skill:///global/scion",
			wantExternal:  true,
		},
		{
			name:          "empty_registry_global_with_version",
			rawURI:        "skill:///global/scion@^1.0",
			wantRewritten: "skill:///global/scion@^1.0",
			wantExternal:  true,
		},
		{
			name:          "empty_registry_global_with_content_hash",
			rawURI:        "skill:///global/my-skill@" + hashA,
			wantRewritten: "skill:///global/my-skill@" + hashA,
			wantExternal:  true,
		},
		{
			name:          "empty_registry_project_no_version",
			rawURI:        "skill:///project/proj-1/my-skill",
			wantRewritten: "skill://project/my-skill",
			wantExternal:  false,
		},
		{
			name:          "empty_registry_project_with_version",
			rawURI:        "skill:///project/proj-1/my-skill@1.0.0",
			wantRewritten: "skill://project/my-skill@1.0.0",
			wantExternal:  false,
		},
		{
			name:          "empty_registry_project_with_content_hash",
			rawURI:        "skill:///project/proj-1/my-skill@" + hashA,
			wantRewritten: "skill://project/my-skill@" + hashA,
			wantExternal:  false,
		},
		{
			name:          "userinfo_with_sha256_prefix_stripped_preserving_content_hash",
			rawURI:        "skill://" + hashA + "@registry.example.com/global/my-skill@" + hashB,
			wantRewritten: "skill://registry.example.com/global/my-skill@" + hashB,
			wantExternal:  true,
			absentMarker:  hashA,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rewritten, external, warning := rewriteSkillInjectionForExport(tc.rawURI, proj)
			if rewritten != tc.wantRewritten || external != tc.wantExternal || warning != "" {
				t.Errorf("rewriteSkillInjectionForExport(%q) = (%q, %v, %q), want (%q, %v, %q)",
					tc.rawURI, rewritten, external, warning, tc.wantRewritten, tc.wantExternal, "")
			}
			if tc.absentMarker != "" {
				if strings.Contains(rewritten, tc.absentMarker) {
					t.Errorf("rewritten URI %q contains marker %q", rewritten, tc.absentMarker)
				}
				if strings.Contains(warning, tc.absentMarker) {
					t.Errorf("warning %q contains marker %q", warning, tc.absentMarker)
				}
			}
		})
	}
}
