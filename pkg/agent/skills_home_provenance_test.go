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

package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agenthome"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

func TestHomeLocalSkills_ContentHashAndFiles(t *testing.T) {
	agentHome := t.TempDir()
	skillsDir := ".claude/skills"
	skillPath := filepath.Join(agentHome, skillsDir, "my-skill")

	skillMD := []byte("# My Skill\nInstructions.\n")
	refDoc := []byte("# Reference\nDetails.\n")
	script := []byte("#!/bin/sh\necho hi\n")

	if err := os.MkdirAll(filepath.Join(skillPath, "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(skillPath, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Python bytecode should be skipped just like tree copies skip it.
	if err := os.MkdirAll(filepath.Join(skillPath, "__pycache__"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillPath, "SKILL.md"), skillMD, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillPath, "references", "guide.md"), refDoc, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillPath, "scripts", "run.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillPath, "__pycache__", "mod.pyc"), []byte("bytecode"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillPath, "stray.pyc"), []byte("bytecode"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Also add an empty skill dir to confirm it produces empty hash and no files.
	if err := os.MkdirAll(filepath.Join(agentHome, skillsDir, "empty-skill"), 0o755); err != nil {
		t.Fatal(err)
	}

	home, err := agenthome.Open(agentHome)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	entries, err := homeLocalSkills(home, skillsDir, nil, nil)
	if err != nil {
		t.Fatalf("homeLocalSkills: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}

	byName := map[string]SkillResolutionEntry{}
	for _, e := range entries {
		byName[e.Name] = e
	}

	got := byName["my-skill"]
	wantFiles := []FileEntry{
		{Path: "SKILL.md", Hash: transfer.HashBytes(skillMD)},
		{Path: "references/guide.md", Hash: transfer.HashBytes(refDoc)},
		{Path: "scripts/run.sh", Hash: transfer.HashBytes(script)},
	}
	wantTransfer := []transfer.FileInfo{
		{Path: "SKILL.md", Hash: transfer.HashBytes(skillMD)},
		{Path: "references/guide.md", Hash: transfer.HashBytes(refDoc)},
		{Path: "scripts/run.sh", Hash: transfer.HashBytes(script)},
	}
	wantHash := transfer.ComputeContentHashV1(wantTransfer)

	if got.ContentHash != wantHash {
		t.Errorf("ContentHash = %q, want %q", got.ContentHash, wantHash)
	}
	if len(got.Files) != len(wantFiles) {
		t.Fatalf("Files = %+v, want %+v", got.Files, wantFiles)
	}
	for i := range wantFiles {
		if got.Files[i] != wantFiles[i] {
			t.Errorf("Files[%d] = %+v, want %+v", i, got.Files[i], wantFiles[i])
		}
	}

	// Mutating a file must change the content hash.
	if err := os.WriteFile(filepath.Join(skillPath, "SKILL.md"), []byte("# Modified\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	updated, err := homeLocalSkills(home, skillsDir, nil, nil)
	if err != nil {
		t.Fatalf("homeLocalSkills after edit: %v", err)
	}
	for _, e := range updated {
		if e.Name == "my-skill" && e.ContentHash == wantHash {
			t.Errorf("expected ContentHash to change after modifying SKILL.md, still %q", e.ContentHash)
		}
	}

	empty := byName["empty-skill"]
	if empty.ContentHash != "" || len(empty.Files) != 0 {
		t.Errorf("empty-skill = {hash:%q files:%v}, want empty", empty.ContentHash, empty.Files)
	}
}

func TestHomeLocalSkills_Provenance(t *testing.T) {
	agentHome := t.TempDir()
	skillsDir := ".claude/skills"
	for _, name := range []string{"tpl-skill", "hc-skill", "plat-skill", "untracked"} {
		dir := filepath.Join(agentHome, skillsDir, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	home, err := agenthome.Open(agentHome)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	prov := map[string]localSkillProvenance{
		"tpl-skill":  {Scope: "template", Revision: "sha256:1111111111111111111111111111111111111111111111111111111111111111"},
		"hc-skill":   {Scope: "harness-config", Revision: "sha256:2222222222222222222222222222222222222222222222222222222222222222"},
		"plat-skill": {Scope: "platform", Revision: "nightly-20261202"},
	}

	entries, err := homeLocalSkills(home, skillsDir, nil, prov)
	if err != nil {
		t.Fatalf("homeLocalSkills: %v", err)
	}
	byName := map[string]SkillResolutionEntry{}
	for _, e := range entries {
		byName[e.Name] = e
	}

	for name, want := range prov {
		got := byName[name]
		if got.Scope != want.Scope || got.ResolvedVersion != want.Revision {
			t.Errorf("%s: got (scope=%q, rev=%q), want (%q, %q)", name, got.Scope, got.ResolvedVersion, want.Scope, want.Revision)
		}
		if !transfer.IsContentHash(got.ContentHash) {
			t.Errorf("%s: expected sha256 content hash, got %q", name, got.ContentHash)
		}
	}

	untracked := byName["untracked"]
	if untracked.Scope != "" || untracked.ResolvedVersion != "" {
		t.Errorf("untracked: expected empty scope/version, got (%q, %q)", untracked.Scope, untracked.ResolvedVersion)
	}
	if !transfer.IsContentHash(untracked.ContentHash) {
		t.Errorf("untracked: expected sha256 content hash, got %q", untracked.ContentHash)
	}
}

func TestHomeLocalSkills_SkipsSymlinksInsideSkillDir(t *testing.T) {
	agentHome := t.TempDir()
	skillsDir := ".claude/skills"
	skillPath := filepath.Join(agentHome, skillsDir, "linked-skill")
	if err := os.MkdirAll(skillPath, 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := []byte("# Real Skill\n")
	if err := os.WriteFile(filepath.Join(skillPath, "SKILL.md"), skillMD, 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(skillPath, "escape.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	entries := localSkillsForTest(t, agentHome, skillsDir)
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	got := entries[0]
	if len(got.Files) != 1 || got.Files[0].Path != "SKILL.md" {
		t.Fatalf("expected only SKILL.md (symlink skipped), got %+v", got.Files)
	}
	wantHash := transfer.ComputeContentHashV1([]transfer.FileInfo{
		{Path: "SKILL.md", Hash: transfer.HashBytes(skillMD)},
	})
	if got.ContentHash != wantHash {
		t.Errorf("ContentHash = %q, want %q", got.ContentHash, wantHash)
	}
}

func TestCollectLocalSkillProvenance_Precedence(t *testing.T) {
	tmp := t.TempDir()
	skillsDir := ".claude/skills"

	// Harness-config with two skills in home/.claude/skills/
	hcPath := filepath.Join(tmp, "hc")
	for _, name := range []string{"hc-only", "shared"} {
		dir := filepath.Join(hcPath, "home", skillsDir, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("hc "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(hcPath, "config.yaml"), []byte("harness: claude\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hcDir := &config.HarnessConfigDir{Name: "claude", Path: hcPath}
	hcRev := config.ComputeHarnessConfigRevision(hcPath)

	// Base local template providing home skill overriding "shared" and skills/ "tpl-base" and "tpl-override"
	basePath := filepath.Join(tmp, "templates", "base")
	for _, rel := range []string{
		filepath.Join("home", skillsDir, "shared", "SKILL.md"),
		filepath.Join("skills", "tpl-base", "SKILL.md"),
		filepath.Join("skills", "tpl-override", "SKILL.md"),
	} {
		full := filepath.Join(basePath, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("base "+rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	baseTpl := &config.Template{Name: "base", Path: basePath}

	// Child template in a content-addressed cache directory overriding "tpl-override"
	childHash := "sha256:" + strings.Repeat("a", 64)
	childPath := filepath.Join(tmp, "cache", childHash)
	if err := os.MkdirAll(filepath.Join(childPath, "skills", "tpl-override"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(childPath, "skills", "tpl-override", "SKILL.md"), []byte("child"), 0o644); err != nil {
		t.Fatal(err)
	}
	childTpl := &config.Template{Name: "", Path: childPath}

	origVersion := version.Version
	version.Version = "v0.9.9-test"
	defer func() { version.Version = origVersion }()

	prov := collectLocalSkillProvenance(
		hcDir,
		hcRev,
		[]*config.Template{baseTpl, childTpl},
		skillsDir,
		map[string]bool{"scion-messaging": true},
	)

	if got := prov["hc-only"]; got.Scope != "harness-config" || got.Revision != hcRev {
		t.Errorf("hc-only = %+v, want scope=harness-config rev=%q", got, hcRev)
	}
	baseRev := templateRevision(baseTpl)
	if !transfer.IsContentHash(baseRev) {
		t.Fatalf("expected sha256 base template revision, got %q", baseRev)
	}
	if got := prov["shared"]; got.Scope != "template" || got.Revision != baseRev {
		t.Errorf("shared = %+v, want scope=template rev=%q", got, baseRev)
	}
	if got := prov["tpl-base"]; got.Scope != "template" || got.Revision != baseRev {
		t.Errorf("tpl-base = %+v, want scope=template rev=%q", got, baseRev)
	}
	if got := prov["tpl-override"]; got.Scope != "template" || got.Revision != childHash {
		t.Errorf("tpl-override = %+v, want scope=template rev=%q", got, childHash)
	}
	if got := prov["scion-messaging"]; got.Scope != "platform" || got.Revision != "v0.9.9-test" {
		t.Errorf("scion-messaging = %+v, want scope=platform rev=v0.9.9-test", got)
	}
}

func TestProvisionAgent_ResolvedSkillsRecordsLocalHashAndRevision(t *testing.T) {
	tmpDir := t.TempDir()

	oldWd, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }()

	originalHome := os.Getenv("HOME")
	defer func() { _ = os.Setenv("HOME", originalHome) }()
	if err := os.Setenv("HOME", tmpDir); err != nil {
		t.Fatal(err)
	}

	globalScionDir := filepath.Join(tmpDir, ".scion")
	globalTemplatesDir := filepath.Join(globalScionDir, "templates")
	if err := os.MkdirAll(globalTemplatesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	seedTestHarnessConfig(t, globalScionDir, "claude", "claude")

	// Add a local skill inside the harness-config home directory.
	hcPath := filepath.Join(globalScionDir, "harness-configs", "claude")
	hcSkillMD := []byte("# Harness Config Skill\n")
	if err := os.MkdirAll(filepath.Join(hcPath, "home", ".claude", "skills", "hc-local-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hcPath, "home", ".claude", "skills", "hc-local-skill", "SKILL.md"), hcSkillMD, 0o644); err != nil {
		t.Fatal(err)
	}
	wantHCRev := config.ComputeHarnessConfigRevision(hcPath)

	// Create a template with a local skill and one registry skill reference.
	tplDir := filepath.Join(globalTemplatesDir, "local-hash-tpl")
	if err := os.MkdirAll(filepath.Join(tplDir, "skills", "tpl-local-skill", "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	tplConfig := `{
		"default_harness_config": "claude",
		"skills": [
			{"uri": "skill://scion/global/reg-skill@1.0.0"}
		]
	}`
	if err := os.WriteFile(filepath.Join(tplDir, "scion-agent.json"), []byte(tplConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	tplSkillMD := []byte("# Template Local Skill\n")
	tplRefMD := []byte("# Template Ref\n")
	if err := os.WriteFile(filepath.Join(tplDir, "skills", "tpl-local-skill", "SKILL.md"), tplSkillMD, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tplDir, "skills", "tpl-local-skill", "references", "ref.md"), tplRefMD, 0o644); err != nil {
		t.Fatal(err)
	}
	wantTplRev := templateRevision(&config.Template{Name: "local-hash-tpl", Path: tplDir})

	projectDir := filepath.Join(tmpDir, "project")
	projectScionDir := filepath.Join(projectDir, ".scion")
	if err := os.MkdirAll(projectScionDir, 0o755); err != nil {
		t.Fatal(err)
	}

	resolver := &mockResolver{
		resolved: []ResolvedSkill{
			{
				Name:    "reg-skill",
				URI:     "skill://scion/global/reg-skill@1.0.0",
				Version: "1.0.0",
				Files:   []ResolvedFile{},
			},
		},
	}

	origVersion := version.Version
	version.Version = "nightly-20261202"
	defer func() { version.Version = origVersion }()

	ctx := ContextWithSkillResolver(context.Background(), resolver)
	agentHome, _, _, err := ProvisionAgent(ctx, "local-hash-agent", "local-hash-tpl", "", "", projectScionDir, "", "", "", "")
	if err != nil {
		t.Fatalf("ProvisionAgent failed: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(agentHome, ".scion", "resolved-skills.json"))
	if err != nil {
		t.Fatalf("read resolved-skills.json: %v", err)
	}
	var rec SkillResolutionRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("unmarshal resolved-skills.json: %v", err)
	}

	byName := map[string]SkillResolutionEntry{}
	for _, s := range rec.Skills {
		byName[s.Name] = s
	}

	// Check harness-config local skill.
	hcEntry, ok := byName["hc-local-skill"]
	if !ok {
		t.Fatalf("missing hc-local-skill in resolved-skills.json: %+v", rec.Skills)
	}
	wantHCHash := transfer.ComputeContentHashV1([]transfer.FileInfo{
		{Path: "SKILL.md", Hash: transfer.HashBytes(hcSkillMD)},
	})
	if hcEntry.Source != "local" || hcEntry.Scope != "harness-config" || hcEntry.ResolvedVersion != wantHCRev || hcEntry.ContentHash != wantHCHash {
		t.Errorf("hc-local-skill = %+v, want source=local scope=harness-config version=%q hash=%q",
			hcEntry, wantHCRev, wantHCHash)
	}
	if len(hcEntry.Files) != 1 || hcEntry.Files[0].Path != "SKILL.md" {
		t.Errorf("hc-local-skill files = %+v", hcEntry.Files)
	}

	// Check template local skill.
	tplEntry, ok := byName["tpl-local-skill"]
	if !ok {
		t.Fatalf("missing tpl-local-skill in resolved-skills.json: %+v", rec.Skills)
	}
	wantTplHash := transfer.ComputeContentHashV1([]transfer.FileInfo{
		{Path: "SKILL.md", Hash: transfer.HashBytes(tplSkillMD)},
		{Path: "references/ref.md", Hash: transfer.HashBytes(tplRefMD)},
	})
	if tplEntry.Source != "local" || tplEntry.Scope != "template" || tplEntry.ResolvedVersion != wantTplRev || tplEntry.ContentHash != wantTplHash {
		t.Errorf("tpl-local-skill = %+v, want source=local scope=template version=%q hash=%q",
			tplEntry, wantTplRev, wantTplHash)
	}
	if len(tplEntry.Files) != 2 || tplEntry.Files[0].Path != "SKILL.md" || tplEntry.Files[1].Path != "references/ref.md" {
		t.Errorf("tpl-local-skill files = %+v", tplEntry.Files)
	}

	// Check that every injected platform skill has a content hash, file list, and platform provenance.
	var sawPlatform bool
	for _, s := range rec.Skills {
		if s.Scope == "platform" {
			sawPlatform = true
			if s.Source != "local" {
				t.Errorf("platform skill %s: Source = %q, want local", s.Name, s.Source)
			}
			if s.ResolvedVersion != "nightly-20261202" {
				t.Errorf("platform skill %s: ResolvedVersion = %q, want nightly-20261202", s.Name, s.ResolvedVersion)
			}
			if !transfer.IsContentHash(s.ContentHash) {
				t.Errorf("platform skill %s: ContentHash = %q, want sha256:...", s.Name, s.ContentHash)
			}
			if len(s.Files) == 0 {
				t.Errorf("platform skill %s: expected non-empty Files", s.Name)
			}
		}
	}
	if !sawPlatform {
		t.Errorf("expected at least one platform skill in resolved-skills.json, got %+v", rec.Skills)
	}
}

func TestHomeLocalSkills_UnreadableFileOrSubdirLeavesSkillUnhashed(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX permission test requires non-root Unix")
	}

	agentHome := t.TempDir()
	skillsDir := ".claude/skills"

	// Case 1: unreadable regular file alongside a readable file.
	fileSkill := filepath.Join(agentHome, skillsDir, "unreadable-file-skill")
	if err := os.MkdirAll(fileSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fileSkill, "SKILL.md"), []byte("# Skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(fileSkill, "secret.md")
	if err := os.WriteFile(secretFile, []byte("cannot read"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(secretFile, 0o644) })

	// Case 2: unreadable subdirectory alongside a readable file.
	dirSkill := filepath.Join(agentHome, skillsDir, "unreadable-dir-skill")
	privateDir := filepath.Join(dirSkill, "private")
	if err := os.MkdirAll(privateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirSkill, "SKILL.md"), []byte("# Skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privateDir, "nested.md"), []byte("nested"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(privateDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(privateDir, 0o755) })

	home, err := agenthome.Open(agentHome)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	entries, err := homeLocalSkills(home, skillsDir, nil, nil)
	if err != nil {
		t.Fatalf("homeLocalSkills: %v", err)
	}
	byName := map[string]SkillResolutionEntry{}
	for _, e := range entries {
		byName[e.Name] = e
	}

	for _, name := range []string{"unreadable-file-skill", "unreadable-dir-skill"} {
		got, ok := byName[name]
		if !ok {
			t.Fatalf("missing %s entry", name)
		}
		if got.ContentHash != "" || len(got.Files) != 0 {
			t.Errorf("%s = {hash:%q files:%+v}, want empty hash and no files on read error", name, got.ContentHash, got.Files)
		}
	}
}

func TestRerenderSkills_PreservesLocalProvenanceByContentHash(t *testing.T) {
	f := newRerenderFixture(t)
	h := &harness.Generic{}
	skillsDir := h.SkillsDir()

	// Create a local template with two skills: "tsk" (unchanged in home,
	// edited in template before rerender) and "edited-skill" (mutated in home
	// before rerender).
	tplDir := filepath.Join(t.TempDir(), "tpl")
	for name, content := range map[string]string{
		"tsk":          "# tsk v1\n",
		"edited-skill": "# edited v1\n",
	} {
		dir := filepath.Join(tplDir, "skills", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tpl := &config.Template{Name: "tpl", Path: tplDir}
	revAtProvision := templateRevision(tpl)
	if !transfer.IsContentHash(revAtProvision) {
		t.Fatalf("expected sha256 template revision, got %q", revAtProvision)
	}

	// Provision template skills into the agent home, plus a platform skill.
	if _, err := installTemplateSkills(f.agentHome, []*config.Template{tpl}, skillsDir); err != nil {
		t.Fatalf("installTemplateSkills: %v", err)
	}
	platDir := filepath.Join(f.agentHome, skillsDir, "scion-messaging")
	if err := os.MkdirAll(platDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(platDir, "SKILL.md"), []byte("# scion-messaging\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	origVersion := version.Version
	version.Version = "v0.9.9-test"
	defer func() { version.Version = origVersion }()

	resolver := &countingSkillResolver{}
	prov := collectLocalSkillProvenance(nil, "", []*config.Template{tpl}, skillsDir, map[string]bool{"scion-messaging": true})
	provCtx := contextWithLocalSkillProvenance(ContextWithSkillResolver(context.Background(), resolver), prov)
	initialSkills := []api.SkillReference{{URI: "hub://skills/initial-reg"}}
	initialRec, err := resolveAndInstallSkills(provCtx, "a", "", h, f.agentHome, initialSkills)
	if err != nil {
		t.Fatalf("initial resolveAndInstallSkills: %v", err)
	}
	if initialRec == nil {
		t.Fatalf("expected non-nil initial SkillResolutionRecord")
	}

	initialByName := map[string]SkillResolutionEntry{}
	for _, s := range initialRec.Skills {
		initialByName[s.Name] = s
	}
	tskHashV1 := initialByName["tsk"].ContentHash
	platHash := initialByName["scion-messaging"].ContentHash
	editedOrigHash := initialByName["edited-skill"].ContentHash
	if tskHashV1 == "" || platHash == "" || editedOrigHash == "" {
		t.Fatalf("expected non-empty initial hashes: %+v", initialByName)
	}

	// (a) Edit the live template after provisioning so its current revision changes.
	if err := os.WriteFile(filepath.Join(tplDir, "skills", "tsk", "SKILL.md"), []byte("# tsk v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	revNow := templateRevision(tpl)
	if revNow == revAtProvision {
		t.Fatalf("expected live template revision to change after edit, still %q", revNow)
	}

	// (c) Mutate edited-skill in the agent home so its content no longer matches provision time.
	if err := os.WriteFile(filepath.Join(f.agentHome, skillsDir, "edited-skill", "SKILL.md"), []byte("# edited in home\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// (d) Add an untracked local skill directly in the agent home.
	manualDir := filepath.Join(f.agentHome, skillsDir, "manual-skill")
	if err := os.MkdirAll(manualDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manualDir, "SKILL.md"), []byte("# manual\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Trigger a skills rerender with a changed registry skills list.
	skills := []api.SkillReference{{URI: "hub://skills/review"}}
	cfg := &api.ScionConfig{Skills: skills}
	inline := &api.ScionConfig{Skills: skills, ChangedFields: []string{"skills"}}
	rerenderCtx := ContextWithSkillResolver(context.Background(), resolver)
	if _, err := rerenderProvisionedFiles(rerenderCtx, f.inputs(h, []string{"skills"}, cfg, inline, []*config.Template{tpl})); err != nil {
		t.Fatalf("rerenderProvisionedFiles: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(f.agentHome, ".scion", resolvedSkillsInputName))
	if err != nil {
		t.Fatalf("read resolved-skills.json: %v", err)
	}
	var after SkillResolutionRecord
	if err := json.Unmarshal(data, &after); err != nil {
		t.Fatalf("unmarshal resolved-skills.json: %v", err)
	}
	afterByName := map[string]SkillResolutionEntry{}
	for _, s := range after.Skills {
		afterByName[s.Name] = s
	}

	// (a) Template skill unchanged in home must keep provisioning revision, not live revNow.
	tsk := afterByName["tsk"]
	if tsk.ContentHash != tskHashV1 {
		t.Errorf("tsk ContentHash = %q, want %q", tsk.ContentHash, tskHashV1)
	}
	if tsk.Scope != "template" || tsk.ResolvedVersion != revAtProvision {
		t.Errorf("tsk provenance = (scope=%q, rev=%q), want (template, %q) (must not be live %q)",
			tsk.Scope, tsk.ResolvedVersion, revAtProvision, revNow)
	}

	// (b) Platform skill must keep scope=platform and build version across rerender.
	plat := afterByName["scion-messaging"]
	if plat.ContentHash != platHash {
		t.Errorf("scion-messaging ContentHash = %q, want %q", plat.ContentHash, platHash)
	}
	if plat.Scope != "platform" || plat.ResolvedVersion != "v0.9.9-test" {
		t.Errorf("scion-messaging provenance = (scope=%q, rev=%q), want (platform, v0.9.9-test)",
			plat.Scope, plat.ResolvedVersion)
	}

	// (c) Mutated local skill must drop old provenance rather than keeping stale revision.
	edited := afterByName["edited-skill"]
	if edited.ContentHash == "" || edited.ContentHash == editedOrigHash {
		t.Errorf("edited-skill ContentHash = %q, want new non-empty hash != %q", edited.ContentHash, editedOrigHash)
	}
	if edited.Scope != "" || edited.ResolvedVersion != "" {
		t.Errorf("edited-skill provenance = (scope=%q, rev=%q), want empty after home content changed",
			edited.Scope, edited.ResolvedVersion)
	}

	// (d) New local skill with no prior entry must have hash and empty provenance.
	manual := afterByName["manual-skill"]
	if !transfer.IsContentHash(manual.ContentHash) {
		t.Errorf("manual-skill ContentHash = %q, want sha256:...", manual.ContentHash)
	}
	if manual.Scope != "" || manual.ResolvedVersion != "" {
		t.Errorf("manual-skill provenance = (scope=%q, rev=%q), want empty", manual.Scope, manual.ResolvedVersion)
	}

	// Registry skill from rerender is also recorded.
	if _, ok := afterByName["review"]; !ok {
		t.Errorf("expected rerendered registry skill 'review' in record: %+v", after.Skills)
	}
}

func TestRerenderSkills_MissingOrCorruptPriorRecord(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, agentHome string)
	}{
		{
			name:  "missing",
			setup: func(*testing.T, string) {},
		},
		{
			name: "corrupt_json",
			setup: func(t *testing.T, agentHome string) {
				p := filepath.Join(agentHome, ".scion", resolvedSkillsInputName)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte("{not-json"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRerenderFixture(t)
			h := &harness.Generic{}
			skillDir := filepath.Join(f.agentHome, h.SkillsDir(), "local-one")
			if err := os.MkdirAll(skillDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# local\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, f.agentHome)

			resolver := &countingSkillResolver{}
			ctx := ContextWithSkillResolver(context.Background(), resolver)
			skills := []api.SkillReference{{URI: "hub://skills/review"}}
			cfg := &api.ScionConfig{Skills: skills}
			inline := &api.ScionConfig{Skills: skills, ChangedFields: []string{"skills"}}
			if _, err := rerenderProvisionedFiles(ctx, f.inputs(h, []string{"skills"}, cfg, inline, nil)); err != nil {
				t.Fatalf("rerenderProvisionedFiles: %v", err)
			}

			data, err := os.ReadFile(filepath.Join(f.agentHome, ".scion", resolvedSkillsInputName))
			if err != nil {
				t.Fatalf("read resolved-skills.json: %v", err)
			}
			var rec SkillResolutionRecord
			if err := json.Unmarshal(data, &rec); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			var found bool
			for _, s := range rec.Skills {
				if s.Name == "local-one" {
					found = true
					if !transfer.IsContentHash(s.ContentHash) {
						t.Errorf("local-one ContentHash = %q, want sha256:...", s.ContentHash)
					}
					if s.Scope != "" || s.ResolvedVersion != "" {
						t.Errorf("local-one provenance = (%q, %q), want empty", s.Scope, s.ResolvedVersion)
					}
				}
			}
			if !found {
				t.Fatalf("local-one missing from record: %+v", rec.Skills)
			}
		})
	}
}
