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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestReferenceExport_ExcludesAppManagedAndInstanceOnlyItems_AC6 verifies
// design-app.md §4.9 and §11 AC-6:
//   - appMode=reference emits v1alpha2 with application.source, excludes all 6
//     app-managed resource kinds, keeps user-owned rows, and leaks ZERO
//     instance-only items (secrets values, sensitive env values, non-portable
//     settings, workspace gitRemote/defaultBranch, custom labels, broker/GH/Git
//     identity bindings).
//   - appMode=inline emits v1alpha1 with no application section and includes
//     app rows as ordinary content.
func TestReferenceExport_ExcludesAppManagedAndInstanceOnlyItems_AC6(t *testing.T) {
	const (
		secretSentinel       = "SUPER_SECRET_TOKEN_VALUE_DO_NOT_LEAK"
		sensitiveEnvSentinel = "SENSITIVE_ENV_VALUE_DO_NOT_LEAK"
		gitRemoteSentinel    = "https://github.com/acme/private-instance-workspace.git"
		branchSentinel       = "instance-secret-branch"
		customLabelSentinel  = "instance-only-label-val"
		brokerSentinel       = "broker-instance-uuid-123"
		gcpSASentinel        = "instance-sa@my-gcp-proj.iam.gserviceaccount.com"
	)

	installID := int64(99999)
	src := &fakeExportSource{
		project: &store.Project{
			ID:                     "proj-bound",
			Name:                   "Bound Project",
			Slug:                   "bound-project",
			GitRemote:              gitRemoteSentinel,
			DefaultRuntimeBrokerID: brokerSentinel,
			GitHubInstallationID:   &installID,
			GitIdentity:            &store.GitIdentityConfig{Name: "Alice Instance", Email: "alice@example.com"},
			Labels: map[string]string{
				store.LabelWorkspaceMode: "worktree-per-agent",
				store.LabelDefaultBranch: branchSentinel,
				"team":                   customLabelSentinel,
			},
			Annotations: map[string]string{
				"scion.io/default-template":          "app-worker",
				"scion.io/default-gcp-identity-mode": "assign",
				"scion.io/default-gcp-identity-sa":   gcpSASentinel,
			},
		},
		templates: []store.Template{
			{ID: "t-app", Slug: "app-worker", Name: "app-worker", Status: store.TemplateStatusActive, ManagedBy: store.ManagedByApp},
			{ID: "t-user", Slug: "user-helper", Name: "user-helper", Status: store.TemplateStatusActive},
		},
		files: map[string][]projectbundle.FileContent{
			"t-app":  {{Path: "scion-agent.yaml", Data: []byte("harness: claude\n"), Mode: 0o644}},
			"t-user": {{Path: "scion-agent.yaml", Data: []byte("harness: gemini\n"), Mode: 0o644}},
		},
		harnessConfigs: []store.HarnessConfig{
			{ID: "hc-app", Slug: "app-hc", Name: "app-hc", Status: store.HarnessConfigStatusActive, ManagedBy: store.ManagedByApp},
			{ID: "hc-user", Slug: "user-hc", Name: "user-hc", Status: store.HarnessConfigStatusActive},
		},
		hcFiles: map[string][]projectbundle.FileContent{
			"hc-app":  {{Path: "config.yaml", Data: []byte("harness: claude\n"), Mode: 0o644}},
			"hc-user": {{Path: "config.yaml", Data: []byte("harness: gemini\n"), Mode: 0o644}},
		},
		skills: []store.Skill{
			{ID: "sk-app", Slug: "app-skill", Name: "app-skill", Status: "active", ManagedBy: store.ManagedByApp},
			{ID: "sk-user", Slug: "user-skill", Name: "user-skill", Status: "active"},
		},
		skillVersions: map[string][]store.SkillVersion{
			"sk-app":  {{ID: "sv-app", SkillID: "sk-app", Version: "1.0.0", Status: store.SkillVersionStatusPublished}},
			"sk-user": {{ID: "sv-user", SkillID: "sk-user", Version: "1.0.0", Status: store.SkillVersionStatusPublished}},
		},
		skillFiles: map[string][]projectbundle.FileContent{
			"sk-app/1.0.0":  {{Path: "SKILL.md", Data: []byte("---\nname: app-skill\n---\n"), Mode: 0o644}},
			"sk-user/1.0.0": {{Path: "SKILL.md", Data: []byte("---\nname: user-skill\n---\n"), Mode: 0o644}},
		},
		injections: []store.SkillInjection{
			{SkillURI: "skill://project/proj-bound/app-skill@1.0.0", ManagedBy: store.ManagedByApp, SortOrder: 1},
			{SkillURI: "skill://project/proj-bound/user-skill@1.0.0", SortOrder: 2},
		},
		envVars: []store.EnvVar{
			{Key: "APP_ENV", Value: "from-app", ManagedBy: store.ManagedByApp},
			{Key: "USER_ENV", Value: "from-user"},
			{Key: "USER_SENSITIVE", Value: sensitiveEnvSentinel, Sensitive: true},
		},
		secrets: []store.Secret{
			{Key: "API_KEY", EncryptedValue: secretSentinel, SecretType: store.SecretTypeEnvironment},
		},
		activeHook: &store.ProjectPreStartHook{
			ID:        "h-app",
			Slug:      "app-init",
			Name:      "app-init",
			Script:    "#!/bin/sh\necho app-hook\n",
			Status:    store.ProjectPreStartHookStatusActive,
			ManagedBy: store.ManagedByApp,
		},
	}

	binding := &store.ProjectAppBinding{
		ProjectID:  "proj-bound",
		SourceKind: store.AppSourceKindSCM,
		SourceURL:  "https://github.com/org/my-app/tree/v1.0.0",
		Ref:        "v1.0.0",
		Commit:     "0123456789abcdef0123456789abcdef01234567",
		Digest:     "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Name:       "my-app",
		Version:    "1.0.0",
		MountName:  "my-app",
		PathOnPATH: true,
		ApplyState: store.AppApplyStateOK,
	}

	// 1. Reference export
	refCollector := &Collector{
		ScionVersion: "0.1.0-test",
		AppBinding:   binding,
		AppMode:      AppModeReference,
	}
	refRes, err := refCollector.Collect(context.Background(), src, "proj-bound", nil)
	if err != nil {
		t.Fatalf("reference Collect: %v", err)
	}
	m := refRes.Manifest
	if m.APIVersion != projectbundle.APIVersionV1Alpha2 {
		t.Fatalf("apiVersion = %q, want %q", m.APIVersion, projectbundle.APIVersionV1Alpha2)
	}
	if m.Application == nil || m.Application.Source == nil {
		t.Fatalf("expected application.source in reference export, got %+v", m.Application)
	}
	if m.Application.Source.Digest != binding.Digest || m.Application.Source.Commit != binding.Commit || m.Application.Source.URL != binding.SourceURL {
		t.Fatalf("unexpected application.source: %+v", m.Application.Source)
	}

	// Only user-owned rows should appear in manifest and files.
	if len(m.Templates) != 1 || m.Templates[0].Slug != "user-helper" {
		t.Fatalf("templates = %+v, want only user-helper", m.Templates)
	}
	if len(m.HarnessConfigs) != 1 || m.HarnessConfigs[0].Slug != "user-hc" {
		t.Fatalf("harnessConfigs = %+v, want only user-hc", m.HarnessConfigs)
	}
	if len(m.Skills) != 1 || m.Skills[0].Slug != "user-skill" {
		t.Fatalf("skills = %+v, want only user-skill", m.Skills)
	}
	if len(m.SkillInjections) != 1 || !strings.Contains(m.SkillInjections[0].URI, "user-skill") {
		t.Fatalf("skillInjections = %+v, want only user-skill", m.SkillInjections)
	}
	if m.PreStartHook != nil {
		t.Fatalf("expected app-managed preStartHook to be omitted, got %+v", m.PreStartHook)
	}
	for _, ev := range m.EnvVars {
		if ev.Key == "APP_ENV" {
			t.Fatalf("app-managed env var APP_ENV must be excluded from reference export")
		}
	}

	// Write archive and render manifest YAML to perform byte-level AC-6 leak check.
	var archiveBuf bytes.Buffer
	limits := projectbundle.Limits{}
	if _, err := projectbundle.Write(&archiveBuf, m, refRes.Files, limits); err != nil {
		t.Fatalf("projectbundle.Write reference: %v", err)
	}
	yamlBytes, _, err := projectbundle.RenderManifestYAML(m, refRes.Files, limits)
	if err != nil {
		t.Fatalf("RenderManifestYAML: %v", err)
	}
	manifestStr := string(yamlBytes)
	for _, leaked := range []string{
		secretSentinel,
		sensitiveEnvSentinel,
		gitRemoteSentinel,
		branchSentinel,
		customLabelSentinel,
		brokerSentinel,
		gcpSASentinel,
		"Alice Instance",
		"alice@example.com",
		"app-hook",
	} {
		if strings.Contains(manifestStr, leaked) {
			t.Fatalf("AC-6 leak detected: %q appeared in reference export manifest:\n%s", leaked, manifestStr)
		}
	}
	for _, f := range refRes.Files {
		if strings.Contains(f.Path, "app-worker") || strings.Contains(f.Path, "app-hc") || strings.Contains(f.Path, "app-skill") || strings.Contains(f.Path, "app-init") {
			t.Fatalf("app-managed file %q must not appear in reference export files", f.Path)
		}
	}

	// 2. Inline export produces a v1alpha1 bundle with no application section and all rows included.
	inlineCollector := &Collector{
		ScionVersion: "0.1.0-test",
		AppBinding:   binding,
		AppMode:      AppModeInline,
	}
	inlineRes, err := inlineCollector.Collect(context.Background(), src, "proj-bound", nil)
	if err != nil {
		t.Fatalf("inline Collect: %v", err)
	}
	if inlineRes.Manifest.APIVersion != projectbundle.APIVersionV1Alpha1 {
		t.Fatalf("inline apiVersion = %q, want %q", inlineRes.Manifest.APIVersion, projectbundle.APIVersionV1Alpha1)
	}
	if inlineRes.Manifest.Application != nil {
		t.Fatalf("inline export must not carry application section, got %+v", inlineRes.Manifest.Application)
	}
	if len(inlineRes.Manifest.Templates) != 2 || len(inlineRes.Manifest.HarnessConfigs) != 2 || inlineRes.Manifest.PreStartHook == nil {
		t.Fatalf("inline export should include both app and user rows: tmpls=%d hcs=%d hook=%v",
			len(inlineRes.Manifest.Templates), len(inlineRes.Manifest.HarnessConfigs), inlineRes.Manifest.PreStartHook)
	}
}
