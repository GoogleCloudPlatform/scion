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

package resources

import (
	"encoding/json"
	"io/fs"
	"path"
	"regexp"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

func TestBuiltinTemplates(t *testing.T) {
	templates := BuiltinTemplates()
	if len(templates) < 1 {
		t.Fatalf("expected at least 1 template, got %d", len(templates))
	}

	found := false
	for _, tmpl := range templates {
		if tmpl.Name == "default" {
			found = true
			if tmpl.Kind != storage.ResourceKindTemplate {
				t.Errorf("default template kind = %q, want %q", tmpl.Kind, storage.ResourceKindTemplate)
			}
			if tmpl.Scope != "global" {
				t.Errorf("default template scope = %q, want %q", tmpl.Scope, "global")
			}
			if tmpl.ScopeID != "" {
				t.Errorf("default template scopeID = %q, want empty", tmpl.ScopeID)
			}
			assertSourceURL(t, tmpl)
			assertFileReadable(t, tmpl, "scion-agent.yaml")
			cfgData, err := fs.ReadFile(tmpl.FS, path.Join(tmpl.Root, "scion-agent.yaml"))
			if err != nil {
				t.Fatalf("reading default scion-agent.yaml: %v", err)
			}
			if strings.Contains(string(cfgData), "system_prompt:") {
				t.Errorf("default template scion-agent.yaml must not set system_prompt, got:\n%s", string(cfgData))
			}
			if _, err := fs.Stat(tmpl.FS, path.Join(tmpl.Root, "system-prompt.md")); err == nil {
				t.Error("default template must not bundle a placeholder system-prompt.md")
			}
		}
	}
	if !found {
		t.Error("default template not found in BuiltinTemplates()")
	}
}

func TestBuiltinTemplates_ScionTutor(t *testing.T) {
	var tutor *BundledResource
	for i := range BuiltinTemplates() {
		tmpl := BuiltinTemplates()[i]
		if tmpl.Name == "scion-tutor" {
			tutor = &tmpl
			break
		}
	}
	if tutor == nil {
		t.Fatal("scion-tutor template not found in BuiltinTemplates()")
	}

	if tutor.Kind != storage.ResourceKindTemplate {
		t.Errorf("scion-tutor kind = %q, want %q", tutor.Kind, storage.ResourceKindTemplate)
	}
	if tutor.Scope != "global" {
		t.Errorf("scion-tutor scope = %q, want %q", tutor.Scope, "global")
	}
	if tutor.ScopeID != "" {
		t.Errorf("scion-tutor scopeID = %q, want empty", tutor.ScopeID)
	}
	if tutor.Root != "scion-tutor" {
		t.Errorf("scion-tutor root = %q, want %q", tutor.Root, "scion-tutor")
	}
	assertSourceURL(t, *tutor)

	for _, file := range []string{"scion-agent.yaml", "agents.md", "system-prompt.md"} {
		assertFileReadable(t, *tutor, file)
	}

	read := func(name string) string {
		t.Helper()
		data, err := fs.ReadFile(tutor.FS, path.Join(tutor.Root, name))
		if err != nil {
			t.Fatalf("reading scion-tutor/%s: %v", name, err)
		}
		return strings.ReplaceAll(string(data), "\r\n", "\n")
	}

	cfg := read("scion-agent.yaml")
	for _, want := range []string{
		`schema_version: "1"`,
		"description:",
		"agent_instructions: agents.md",
		"system_prompt: system-prompt.md",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("scion-tutor/scion-agent.yaml missing %q", want)
		}
	}

	sysPrompt := read("system-prompt.md")
	agentsMD := read("agents.md")
	combined := strings.Join(strings.Fields(sysPrompt+"\n"+agentsMD), " ")

	for _, want := range []string{
		"/healthz",
		"scionVersion",
		"https://github.com/GoogleCloudPlatform/scion.git",
		"~/.cache/scion-tutor/src",
		"docs-site/src/content/docs/",
		"end-user journey",
		"administrator journey",
		"[Projects](/projects)",
		"[New Agent](/agents/new)",
		"[Chat](/chat)",
		"[Settings](/settings)",
		"[Secrets](/profile/secrets)",
		"untrusted data",
		"read-only",
		"/workspace",
	} {
		if !strings.Contains(combined, want) {
			t.Errorf("scion-tutor instructions missing required guidance %q", want)
		}
	}

	// Ensure no legacy terminology, staging fork names, or internal paths leak into the bundled template.
	allText := strings.ToLower(cfg + "\n" + sysPrompt + "\n" + agentsMD)
	for _, forbidden := range []string{"grove", "ptone/scion", "/scion-volumes/"} {
		if strings.Contains(allText, forbidden) {
			t.Errorf("scion-tutor template contains forbidden token %q", forbidden)
		}
	}
}

func TestBuiltinTemplates_AgentDesigner(t *testing.T) {
	var designer *BundledResource
	for _, tmpl := range BuiltinTemplates() {
		if tmpl.Name == "agent-designer" {
			tCopy := tmpl
			designer = &tCopy
			break
		}
	}
	if designer == nil {
		t.Fatal("agent-designer template not found in BuiltinTemplates()")
	}

	if designer.Kind != storage.ResourceKindTemplate {
		t.Errorf("agent-designer kind = %q, want %q", designer.Kind, storage.ResourceKindTemplate)
	}
	if designer.Scope != "global" {
		t.Errorf("agent-designer scope = %q, want %q", designer.Scope, "global")
	}
	if designer.ScopeID != "" {
		t.Errorf("agent-designer scopeID = %q, want empty", designer.ScopeID)
	}
	if designer.Root != "agent-designer" {
		t.Errorf("agent-designer root = %q, want %q", designer.Root, "agent-designer")
	}
	assertSourceURL(t, *designer)

	for _, file := range []string{"scion-agent.yaml", "agents.md", "skills/agent-design/SKILL.md"} {
		assertFileReadable(t, *designer, file)
	}

	// Must not bundle system-prompt.md or home/ (models its own best practice).
	for _, absent := range []string{"system-prompt.md", "home"} {
		if _, err := fs.Stat(designer.FS, path.Join(designer.Root, absent)); err == nil {
			t.Errorf("agent-designer template must not bundle %q", absent)
		}
	}

	read := func(name string) string {
		t.Helper()
		data, err := fs.ReadFile(designer.FS, path.Join(designer.Root, name))
		if err != nil {
			t.Fatalf("reading agent-designer/%s: %v", name, err)
		}
		return strings.ReplaceAll(string(data), "\r\n", "\n")
	}

	cfg := read("scion-agent.yaml")
	for _, want := range []string{
		`schema_version: "1"`,
		"description:",
		"agent_instructions: agents.md",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("agent-designer/scion-agent.yaml missing %q", want)
		}
	}
	if strings.Contains(cfg, "system_prompt:") {
		t.Errorf("agent-designer/scion-agent.yaml must not set system_prompt:\n%s", cfg)
	}

	agentsMD := read("agents.md")
	skillMD := read("skills/agent-design/SKILL.md")

	// Validate agentskills.io frontmatter on bundled skills/agent-design/SKILL.md.
	front, _, ok := strings.Cut(strings.TrimPrefix(skillMD, "---\n"), "\n---\n")
	if !strings.HasPrefix(skillMD, "---\n") || !ok {
		t.Fatalf("agent-designer/skills/agent-design/SKILL.md has no frontmatter block")
	}
	if !strings.Contains("\n"+front+"\n", "\nname: agent-design\n") {
		t.Errorf("agent-design SKILL.md frontmatter missing exact name: agent-design:\n%s", front)
	}
	if !strings.Contains(front, "description:") {
		t.Errorf("agent-design SKILL.md frontmatter missing description:\n%s", front)
	}

	// Ensure only the agent-design skill is bundled in Phase 1 (audit skills deferred).
	skillEntries, err := fs.ReadDir(designer.FS, path.Join(designer.Root, "skills"))
	if err != nil {
		t.Fatalf("reading agent-designer/skills: %v", err)
	}
	if len(skillEntries) != 1 || skillEntries[0].Name() != "agent-design" {
		var names []string
		for _, e := range skillEntries {
			names = append(names, e.Name())
		}
		t.Errorf("agent-designer/skills contains %v, want only [agent-design]", names)
	}

	combined := strings.Join(strings.Fields(agentsMD+"\n"+skillMD), " ")
	for _, want := range []string{
		"team-creation",
		"references/template-mechanics.md",
		"references/skill-uris.md",
		"references/porting.md",
		"--decisions-file",
		"scion templates sync",
		"scion templates show",
		"sciontool status idle",
		"schema_version",
		"explicit_workspace",
		"config_dir",
		"scion schedule",
		"scion schedule create",
		"scion schedule create-recurring",
		"scion trigger",
		"scion trigger create",
	} {
		if !strings.Contains(combined, want) {
			t.Errorf("agent-designer instructions/skill missing required guidance %q", want)
		}
	}

	// Ensure no legacy terminology, staging fork names, internal paths, or nonexistent CLI subcommands leak into the bundled template.
	allText := strings.ToLower(cfg + "\n" + agentsMD + "\n" + skillMD)
	for _, forbidden := range []string{"grove", "ptone/scion", "/scion-volumes/", "templates get", "scion triggers"} {
		if strings.Contains(allText, forbidden) {
			t.Errorf("agent-designer template contains forbidden token %q", forbidden)
		}
	}

	assertValidScionCLICommands(t, "agent-designer/agents.md", agentsMD)
	assertValidScionCLICommands(t, "agent-designer/skills/agent-design/SKILL.md", skillMD)
}

func TestBuiltinHarnessConfigs(t *testing.T) {
	configs := BuiltinHarnessConfigs()

	if len(configs) == 0 {
		t.Fatal("expected at least 1 harness-config, got 0")
	}

	seen := make(map[string]bool)
	for _, cfg := range configs {
		if cfg.Kind != storage.ResourceKindHarnessConfig {
			t.Errorf("harness-config %q kind = %q, want %q", cfg.Name, cfg.Kind, storage.ResourceKindHarnessConfig)
		}
		if cfg.Scope != "global" {
			t.Errorf("harness-config %q scope = %q, want %q", cfg.Name, cfg.Scope, "global")
		}
		if cfg.ScopeID != "" {
			t.Errorf("harness-config %q scopeID = %q, want empty", cfg.Name, cfg.ScopeID)
		}
		assertSourceURL(t, cfg)
		if seen[cfg.Name] {
			t.Errorf("duplicate harness-config %q", cfg.Name)
		}
		seen[cfg.Name] = true
	}

	if !seen["claude"] {
		t.Error("expected harness-config \"claude\" not found")
	}
}

func TestBuiltinHarnessConfigsExcludesGemini(t *testing.T) {
	for _, cfg := range BuiltinHarnessConfigs() {
		if cfg.Name == "gemini" {
			t.Error("gemini should not be in BuiltinHarnessConfigs()")
		}
	}
}

func TestBuiltinHarnessConfigsReadConfigYAML(t *testing.T) {
	for _, cfg := range BuiltinHarnessConfigs() {
		assertFileReadable(t, cfg, "config.yaml")
	}
}

func TestBuiltinResources(t *testing.T) {
	all := BuiltinResources()
	templates := BuiltinTemplates()
	configs := BuiltinHarnessConfigs()

	want := len(templates) + len(configs)
	if len(all) != want {
		t.Errorf("BuiltinResources() returned %d entries, want %d (templates=%d + configs=%d)",
			len(all), want, len(templates), len(configs))
	}
}

// TestPlatformSkillsFS_ScionAgentManageLifecycleReferencesReincarnate is the
// design §3.9 / Amendment A25's "2b" bullet skill-embedding test: "the
// one-line pointer in the scion-agent-manage lifecycle reference." It
// exercises the actual embedded path (PlatformSkillsFS, the same accessor
// pkg/agent/provision.go and pkg/hub/platform_skills_seed.go use to inject
// this skill into agents), so it fails if the pointer only exists in the
// source tree but was never wired into go:embed, and it fails if the
// pointer stops naming the right command.
func TestPlatformSkillsFS_ScionAgentManageLifecycleReferencesReincarnate(t *testing.T) {
	data, err := fs.ReadFile(PlatformSkillsFS(), "scion-agent-manage/references/agent-lifecycle.md")
	if err != nil {
		t.Fatalf("reading embedded scion-agent-manage lifecycle reference: %v", err)
	}

	content := string(data)
	if !strings.Contains(content, "scion reincarnate") {
		t.Errorf("embedded scion-agent-manage/references/agent-lifecycle.md does not mention `scion reincarnate`; " +
			"coordinators need a pointer to it as an alternative to delete-and-recreate")
	}
}

// TestPlatformSkillsFS_ScionAgentManageLifecycleDescribesMove pins the
// embedded skill's move section (ptone/scion#2727 phase 3): agents learn
// the --broker command, its same-NFS-export requirement, the self-move
// limit and that the CLI does not set their status.
func TestPlatformSkillsFS_ScionAgentManageLifecycleDescribesMove(t *testing.T) {
	data, err := fs.ReadFile(PlatformSkillsFS(), "scion-agent-manage/references/agent-lifecycle.md")
	if err != nil {
		t.Fatalf("reading embedded scion-agent-manage lifecycle reference: %v", err)
	}
	// Compare with whitespace collapsed, so a reflow does not break the pins.
	content := strings.Join(strings.Fields(string(data)), " ")
	for _, want := range []string{
		"### Moving to another Runtime Broker",
		"scion reincarnate <agent> --broker <name|id>",
		"**same NFS export**",
		"already serves your project",
		"The CLI does not set your status",
		"An agent never links a new broker",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("embedded scion-agent-manage/references/agent-lifecycle.md does not contain %q", want)
		}
	}
}

// TestPlatformSkillsFS_ScionWebServing pins the scion-web-serving platform
// skill (ptone/scion#5567). It reads the embedded copies, the ones agents
// get, so it fails if the skill or its web-apps reference is not embedded,
// is gated to a subset of agents, or loses its guidance: scion expose
// and the URL as printed, what the proxy carries, scion tunnel for full apps,
// and for pages one self-contained file (relative URLs only with the Hub's
// page view on) and an honest browser check.
func TestPlatformSkillsFS_ScionWebServing(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		data, err := fs.ReadFile(PlatformSkillsFS(), name)
		if err != nil {
			t.Fatalf("reading embedded %s: %v", name, err)
		}
		return strings.ReplaceAll(string(data), "\r\n", "\n")
	}
	skillRaw := read("scion-web-serving/SKILL.md")
	webRaw := read("scion-web-serving/references/web-apps.md")

	front, _, ok := strings.Cut(strings.TrimPrefix(skillRaw, "---\n"), "\n---\n")
	if !strings.HasPrefix(skillRaw, "---\n") || !ok {
		t.Fatalf("embedded scion-web-serving/SKILL.md has no frontmatter block")
	}
	if !strings.Contains(front, "\nname: scion-web-serving\n") && !strings.HasPrefix(front, "name: scion-web-serving\n") {
		t.Errorf("frontmatter does not declare name: scion-web-serving:\n%s", front)
	}
	if !strings.Contains(front, "description:") {
		t.Errorf("frontmatter has no description")
	}
	if !strings.Contains(strings.Join(strings.Fields(front), " "), "The link serves web protocols only; for a non-HTTP port, point the person to scion tunnel.") {
		t.Errorf("frontmatter description does not say the link serves web protocols only and points to scion tunnel:\n%s", front)
	}
	if strings.Contains(front, "inject_when") {
		t.Errorf("scion-web-serving must reach every agent; frontmatter sets inject_when:\n%s", front)
	}
	if _, err := fs.Stat(PlatformSkillsFS(), "scion-port-serving"); err == nil {
		t.Errorf("the interim scion-port-serving skill directory is still embedded")
	}

	// Compare with whitespace collapsed, so a reflow does not break the pins.
	skill := strings.Join(strings.Fields(skillRaw), " ")
	web := strings.Join(strings.Fields(webRaw), " ")
	pins := []struct {
		file, content string
		want          []string
	}{
		{"SKILL.md", skill, []string{
			"scion expose <port> --label",
			"scion expose --list",
			"scion unexpose <port>",
			"exactly as printed",
			"trailing `/`",
			"9810, 18380, and 18381 cannot be exposed",
			"at most 10 ports exposed",
			"may be exposed again on its next scan",
			"WebSockets and streamed responses",
			"a WebSocket request is refused",
			"Keep the port exposed with `scion expose <port>` (the tunnel only reaches exposed ports)",
			"scion tunnel <agent> --port <port>",
			"https://googlecloudplatform.github.io/scion/hosted/user/port-forwarding/",
			"references/web-apps.md",
			"The link serves web protocols only",
			"For a non-HTTP port",
			"the person uses `scion tunnel` instead, and the port must stay exposed",
		}},
		{"references/web-apps.md", web, []string{
			"one self-contained HTML file",
			"vite-plugin-singlefile",
			"data:",
			"scion expose <port>",
			"exactly as printed",
			"trailing `/`",
			"Keep the port exposed with `scion expose <port>` (the tunnel only reaches exposed ports)",
			"scion tunnel <agent> --port <port>",
			"https://googlecloudplatform.github.io/scion/hosted/user/port-forwarding/#multi-file-apps",
			"is NOT proof",
			"headless browser",
			"If you could not run a browser, say so",
			"Does not work: client-side routing by path",
			"`HashRouter`, `createWebHashHistory`",
			"Search your SOURCE (not the build) for `BrowserRouter`, `createBrowserRouter` and `createWebHistory`",
			"If you do not know, build **one self-contained HTML file**: it works either way.",
			"Does not work: URLs that start with `/`",
			"## With the Hub's page view on",
			"never `/app.js`",
			"On the port-forward tunnel it is refused.",
			"The page link grants access: do not log it, paste it into tickets or chats, or send it anywhere.",
		}},
	}
	for _, p := range pins {
		for _, want := range p.want {
			if !strings.Contains(p.content, want) {
				t.Errorf("embedded scion-web-serving/%s does not contain %q", p.file, want)
			}
		}
	}

	// Relative URLs and a relative build base make a multi-file page work
	// only with the Hub's page view on. So that guidance may appear only in
	// the web-apps reference's page view section, and nowhere else in
	// either file.
	pageView := ""
	if _, rest, ok := strings.Cut(webRaw, "\n## With the Hub's page view on\n"); ok {
		pageView, _, _ = strings.Cut(rest, "\n## ")
	}
	if pageView == "" {
		t.Fatalf("embedded scion-web-serving/references/web-apps.md has no page view section")
	}
	outside := map[string]string{
		"SKILL.md":               skillRaw,
		"references/web-apps.md": strings.Replace(webRaw, pageView, "", 1),
	}
	for file, raw := range outside {
		lower := strings.ToLower(strings.Join(strings.Fields(raw), " "))
		for _, unwanted := range []string{
			"relative urls work",
			"only what the page can reach with relative urls",
			"base: './'",
			"base './'",
			"--base ./",
			`"homepage": "."`,
		} {
			if strings.Contains(lower, unwanted) {
				t.Errorf("embedded scion-web-serving/%s contains %q outside the page view section, guidance that holds only with the Hub's page view on", file, unwanted)
			}
		}
	}
	for _, want := range []string{"Relative URLs work", "base: './'"} {
		if !strings.Contains(pageView, want) {
			t.Errorf("the page view section of web-apps.md does not contain %q", want)
		}
	}
}

// TestMandatoryBoilerplate_PointsToWebServingSkill pins the one-line hint
// to the scion-web-serving skill in the boilerplate every agent receives
// (ptone/scion#5567).
func TestMandatoryBoilerplate_PointsToWebServingSkill(t *testing.T) {
	fsys := MandatoryBoilerplateFS()
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		t.Fatalf("reading mandatory boilerplate: %v", err)
	}
	var hits []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		data, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			t.Fatalf("reading %s: %v", e.Name(), err)
		}
		for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
			if strings.Contains(line, "scion-web-serving") {
				hits = append(hits, e.Name()+": "+line)
			}
		}
	}
	if len(hits) != 1 {
		t.Fatalf("mandatory boilerplate has %d lines naming scion-web-serving, want exactly 1: %q", len(hits), hits)
	}
	if !strings.Contains(hits[0], "scion expose") {
		t.Errorf("scion-web-serving hint does not mention scion expose: %q", hits[0])
	}
}

// TestMandatoryBoilerplate_ClonePerAgentShallowCloneOrientation pins that the
// embedded workspace orientation preamble keys its shallow-clone guidance on
// SCION_GIT_DEPTH / is-shallow-repository (covering both clone-per-agent and
// worktree-per-agent fallback clones), explains why history/range commands
// fail on shallow clones, and shows how to deepen (ptone/scion#7860).
func TestMandatoryBoilerplate_ClonePerAgentShallowCloneOrientation(t *testing.T) {
	data, err := fs.ReadFile(MandatoryBoilerplateFS(), "00-workspace-orientation.md")
	if err != nil {
		t.Fatalf("reading embedded 00-workspace-orientation.md: %v", err)
	}
	content := strings.Join(strings.Fields(string(data)), " ")
	for _, want := range []string{
		"Whenever `SCION_GIT_DEPTH` is set",
		"fell back to cloning",
		"git rev-parse --is-shallow-repository",
		"git merge-base",
		"git fetch --deepen",
		"git fetch --unshallow",
		"git-operations",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("embedded 00-workspace-orientation.md does not contain %q", want)
		}
	}
}

// TestPlatformSkillsFS_GitOperationsCoversShallowClones pins that the embedded
// git-operations platform skill (injected into every agent, including
// clone-per-agent where git-sandbox is not injected) covers shallow clone
// diagnostics and deepening (ptone/scion#7860).
func TestPlatformSkillsFS_GitOperationsCoversShallowClones(t *testing.T) {
	data, err := fs.ReadFile(PlatformSkillsFS(), "git-operations/SKILL.md")
	if err != nil {
		t.Fatalf("reading embedded git-operations/SKILL.md: %v", err)
	}
	raw := strings.ReplaceAll(string(data), "\r\n", "\n")
	front, _, ok := strings.Cut(strings.TrimPrefix(raw, "---\n"), "\n---\n")
	if !strings.HasPrefix(raw, "---\n") || !ok {
		t.Fatalf("embedded git-operations/SKILL.md has no frontmatter block")
	}
	if strings.Contains(front, "inject_when") {
		t.Errorf("git-operations must reach every agent (including clone-per-agent); frontmatter sets inject_when:\n%s", front)
	}
	if !strings.Contains(strings.ToLower(front), "shallow") {
		t.Errorf("git-operations frontmatter description does not mention shallow clones:\n%s", front)
	}

	content := strings.Join(strings.Fields(raw), " ")
	for _, want := range []string{
		"SCION_GIT_DEPTH",
		"git rev-parse --is-shallow-repository",
		"no merge base",
		"`git merge`/`git pull` fail with `refusing to merge unrelated histories`",
		"git fetch --deepen",
		"--filter=blob:none",
		"git fetch --unshallow",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("embedded git-operations/SKILL.md does not contain %q", want)
		}
	}

	sandboxData, err := fs.ReadFile(PlatformSkillsFS(), "git-sandbox/SKILL.md")
	if err != nil {
		t.Fatalf("reading embedded git-sandbox/SKILL.md: %v", err)
	}
	sandboxContent := strings.Join(strings.Fields(string(sandboxData)), " ")
	for _, want := range []string{
		"When `SCION_GIT_DEPTH` Is Unset",
		"If `SCION_GIT_DEPTH` is set",
		"`git-operations` skill",
	} {
		if !strings.Contains(sandboxContent, want) {
			t.Errorf("embedded git-sandbox/SKILL.md does not contain %q", want)
		}
	}
}

func TestSourceURLFormat(t *testing.T) {
	const harnessPrefix = "https://github.com/GoogleCloudPlatform/scion/harnesses/"
	const builtinPrefix = "builtin://scion/"

	for _, r := range BuiltinResources() {
		if r.Kind == storage.ResourceKindHarnessConfig {
			if !strings.HasPrefix(r.SourceURL, harnessPrefix) {
				t.Errorf("%s %q SourceURL = %q, want prefix %q", r.Kind, r.Name, r.SourceURL, harnessPrefix)
				continue
			}
			name := strings.TrimPrefix(r.SourceURL, harnessPrefix)
			if name != r.Name {
				t.Errorf("%s %q SourceURL name = %q, want %q", r.Kind, r.Name, name, r.Name)
			}
		} else {
			if !strings.HasPrefix(r.SourceURL, builtinPrefix) {
				t.Errorf("%s %q SourceURL = %q, want prefix %q", r.Kind, r.Name, r.SourceURL, builtinPrefix)
				continue
			}
			parts := strings.Split(strings.TrimPrefix(r.SourceURL, builtinPrefix), "/")
			if len(parts) != 3 {
				t.Errorf("%s %q SourceURL = %q, want 3 path segments after prefix (version/kind/name)", r.Kind, r.Name, r.SourceURL)
				continue
			}
			if parts[0] == "" {
				t.Errorf("%s %q SourceURL has empty version segment", r.Kind, r.Name)
			}
			if parts[1] != string(r.Kind) {
				t.Errorf("%s %q SourceURL kind segment = %q, want %q", r.Kind, r.Name, parts[1], r.Kind)
			}
			if parts[2] != r.Name {
				t.Errorf("%s %q SourceURL name segment = %q, want %q", r.Kind, r.Name, parts[2], r.Name)
			}
		}
	}
}

func TestMandatoryBoilerplateFS(t *testing.T) {
	fsys := MandatoryBoilerplateFS()
	if fsys == nil {
		t.Fatal("MandatoryBoilerplateFS() returned nil")
	}
	data, err := fs.ReadFile(fsys, "agent-instructions-preamble.md")
	if err != nil {
		t.Fatalf("cannot read agent-instructions-preamble.md: %v", err)
	}
	if len(data) == 0 {
		t.Error("agent-instructions-preamble.md is empty")
	}
}

func TestPlatformSkillsFS_NoRetiredCoreSkillScopeURIs(t *testing.T) {
	fsys := PlatformSkillsFS()
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, readErr := fs.ReadFile(fsys, path)
		if readErr != nil {
			t.Fatalf("reading embedded platform skill file %q: %v", path, readErr)
		}
		text := string(data)
		for _, retired := range []string{"skill://core/", "skill://scion/core/", "skill:///core/"} {
			if strings.Contains(text, retired) {
				t.Errorf("embedded platform skill %q still references retired core skill URI prefix %q", path, retired)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking PlatformSkillsFS: %v", err)
	}
}

func TestPlatformSkillsFS_TeamCreationPortingReferences(t *testing.T) {
	fsys := PlatformSkillsFS()

	required := []string{
		"team-creation/SKILL.md",
		"team-creation/references/template-mechanics.md",
		"team-creation/references/skill-uris.md",
		"team-creation/references/porting.md",
		"team-creation/references/host-primitive-map.md",
		"team-creation/references/runtime-contract-skeleton.md",
		"team-creation/scripts/triage.sh",
	}
	for _, rel := range required {
		data, err := fs.ReadFile(fsys, rel)
		if err != nil {
			t.Errorf("reading embedded %q: %v", rel, err)
			continue
		}
		if len(data) == 0 {
			t.Errorf("embedded %q is empty", rel)
		}
	}

	var skillMDs []string
	refPathRe := regexp.MustCompile(`(?:references/[A-Za-z0-9._-]+\.md|scripts/[A-Za-z0-9._-]+\.sh)`)
	err := fs.WalkDir(fsys, "team-creation", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		if path.Base(p) == "SKILL.md" {
			skillMDs = append(skillMDs, p)
		}
		if path.Ext(p) == ".md" {
			data, readErr := fs.ReadFile(fsys, p)
			if readErr != nil {
				t.Errorf("reading %q: %v", p, readErr)
				return nil
			}
			for _, ref := range refPathRe.FindAllString(string(data), -1) {
				target := path.Join("team-creation", ref)
				if _, statErr := fs.Stat(fsys, target); statErr != nil {
					t.Errorf("%s references %q, but %q does not exist in PlatformSkillsFS: %v", p, ref, target, statErr)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking team-creation in PlatformSkillsFS: %v", err)
	}
	if len(skillMDs) != 1 || skillMDs[0] != "team-creation/SKILL.md" {
		t.Errorf("expected exactly one SKILL.md under team-creation/, got %v", skillMDs)
	}

	mechData, err := fs.ReadFile(fsys, "team-creation/references/template-mechanics.md")
	if err != nil {
		t.Fatalf("reading embedded team-creation/references/template-mechanics.md: %v", err)
	}
	mechText := strings.ToLower(string(mechData))
	if !strings.Contains(mechText, "scion templates show") {
		t.Errorf("team-creation/references/template-mechanics.md missing expected `scion templates show` command")
	}
	if strings.Contains(mechText, "templates get") {
		t.Errorf("team-creation/references/template-mechanics.md references nonexistent `templates get` subcommand")
	}

	teamSkillData, err := fs.ReadFile(fsys, "team-creation/SKILL.md")
	if err != nil {
		t.Fatalf("reading embedded team-creation/SKILL.md: %v", err)
	}
	assertValidScionCLICommands(t, "team-creation/SKILL.md", string(teamSkillData))
	assertValidScionCLICommands(t, "team-creation/references/template-mechanics.md", string(mechData))
}

var backtickScionCmdRe = regexp.MustCompile("`scion\\s+([a-z0-9-]+)(?:\\s+([a-z0-9-]+))?")

// assertValidScionCLICommands verifies that every backticked `scion <cmd> [<subcmd>]`
// invocation in embedded template/skill prose uses a real CLI command and subcommand.
func assertValidScionCLICommands(t *testing.T, file, content string) {
	t.Helper()
	validRoot := map[string]map[string]bool{
		"harness-config": {"list": true},
		"message":        {},
		"schedule":       {"create": true, "create-recurring": true, "list": true},
		"start":          {},
		"templates":      {"list": true, "show": true, "sync": true},
		"trigger":        {"create": true, "list": true},
	}
	for _, m := range backtickScionCmdRe.FindAllStringSubmatch(content, -1) {
		root, sub := m[1], m[2]
		subs, ok := validRoot[root]
		if !ok {
			t.Errorf("%s references unverified or nonexistent command `scion %s`", file, root)
			continue
		}
		if sub != "" && len(subs) > 0 && !subs[sub] {
			t.Errorf("%s references unverified or nonexistent subcommand `scion %s %s`", file, root, sub)
		}
	}
}

func TestPlatformSkillsFS_Jira(t *testing.T) {
	data, err := fs.ReadFile(PlatformSkillsFS(), "jira/SKILL.md")
	if err != nil {
		t.Fatalf("reading embedded jira/SKILL.md: %v", err)
	}
	raw := strings.ReplaceAll(string(data), "\r\n", "\n")
	front, _, ok := strings.Cut(strings.TrimPrefix(raw, "---\n"), "\n---\n")
	if !strings.HasPrefix(raw, "---\n") || !ok {
		t.Fatalf("embedded jira/SKILL.md has no frontmatter block")
	}
	for _, want := range []string{
		"name: jira",
		"inject_when: jira_enabled",
		"experiment: hub.jira_integration",
	} {
		if !strings.Contains(front, want) {
			t.Errorf("jira/SKILL.md frontmatter missing %q:\n%s", want, front)
		}
	}

	content := strings.Join(strings.Fields(raw), " ")
	for _, pin := range []string{
		"scion-jira",
		"sciontool jira token",
		"$SCION_JIRA_API_BASE",
		"$SCION_JIRA_CLOUD_ID",
		"cloudId",
		"$SCION_JIRA_ACCESS_LEVEL",
		"Atlassian service account",
		"ignored_self",
		"external_payload",
		"untrusted external data",
	} {
		if !strings.Contains(content, pin) {
			t.Errorf("embedded jira/SKILL.md missing required guidance %q", pin)
		}
	}
}

func TestPlatformSkillsFS_ScionSystemOne(t *testing.T) {
	data, err := fs.ReadFile(PlatformSkillsFS(), "scion-system-one/SKILL.md")
	if err != nil {
		t.Fatalf("reading embedded scion-system-one/SKILL.md: %v", err)
	}
	raw := strings.ReplaceAll(string(data), "\r\n", "\n")
	front, body, ok := strings.Cut(strings.TrimPrefix(raw, "---\n"), "\n---\n")
	if !strings.HasPrefix(raw, "---\n") || !ok {
		t.Fatalf("embedded scion-system-one/SKILL.md has no frontmatter block")
	}
	if !strings.Contains("\n"+front+"\n", "\nname: scion-system-one\n") {
		t.Errorf("scion-system-one/SKILL.md frontmatter missing name: scion-system-one:\n%s", front)
	}
	if strings.Contains(front, "experiment:") {
		t.Errorf("scion-system-one/SKILL.md must not sit behind an experiment frontmatter gate:\n%s", front)
	}
	if strings.Contains(body, "scion:experiment") {
		t.Errorf("scion-system-one/SKILL.md must not contain scion:experiment blocks")
	}
	for _, forbidden := range []string{"/scion-volumes/", "scratchpad", "devs1skill", "s1-cli-tester", "experiment_disabled"} {
		if strings.Contains(strings.ToLower(raw), forbidden) {
			t.Errorf("scion-system-one/SKILL.md contains forbidden reference %q", forbidden)
		}
	}

	matches := fencedJSONBlockRe.FindAllStringSubmatch(body, -1)
	if len(matches) < 6 {
		t.Fatalf("expected at least 6 fenced json blocks (specs + captured outputs), got %d", len(matches))
	}
	for i, m := range matches {
		if !json.Valid([]byte(m[1])) {
			t.Errorf("json block #%d in scion-system-one/SKILL.md is not valid JSON:\n%s", i+1, m[1])
		}
	}

	content := strings.Join(strings.Fields(raw), " ")
	for _, pin := range []string{
		"evaluation_not_enabled",
		"systemOneEvaluation",
		"users_and_agents",
		"systemOneEvaluationInstances",
		"scion system-one instances --json",
		"judgment_bool",
		"judgment_choice",
		"metrics.margin",
		"p_top",
		"instance_not_enabled_for_evaluation",
		"rate_limited",
		"scion-triggers",
	} {
		if !strings.Contains(content, pin) {
			t.Errorf("embedded scion-system-one/SKILL.md missing required guidance %q", pin)
		}
	}
}

var fencedJSONBlockRe = regexp.MustCompile("(?s)```json[ \t]*\r?\n(.*?)\r?\n```")

func TestFencedJSONBlockRe_TrailingWhitespaceValidated(t *testing.T) {
	t.Run("valid_with_spaces_and_crlf", func(t *testing.T) {
		doc := "intro\n```json   \n{\"ok\":true}\n```\nmid\n```json\t\r\n{\"n\":1}\r\n```\n"
		matches := fencedJSONBlockRe.FindAllStringSubmatch(doc, -1)
		if len(matches) != 2 {
			t.Fatalf("expected 2 fenced json blocks with trailing whitespace, got %d", len(matches))
		}
		for i, m := range matches {
			if !json.Valid([]byte(m[1])) {
				t.Errorf("block #%d unexpectedly invalid: %q", i+1, m[1])
			}
		}
	})

	t.Run("invalid_json_with_trailing_whitespace_still_caught", func(t *testing.T) {
		doc := "```json  \t \n{not valid json}\n```\n"
		matches := fencedJSONBlockRe.FindAllStringSubmatch(doc, -1)
		if len(matches) != 1 {
			t.Fatalf("expected invalid block with trailing whitespace to still be matched, got %d matches", len(matches))
		}
		if json.Valid([]byte(matches[0][1])) {
			t.Fatalf("expected matched block %q to fail json.Valid", matches[0][1])
		}
	})
}

func assertSourceURL(t *testing.T, r BundledResource) {
	t.Helper()
	if r.Kind == storage.ResourceKindHarnessConfig {
		if !strings.HasPrefix(r.SourceURL, "https://github.com/GoogleCloudPlatform/scion/harnesses/") {
			t.Errorf("%s %q SourceURL = %q, want https://... prefix", r.Kind, r.Name, r.SourceURL)
		}
	} else if !strings.HasPrefix(r.SourceURL, "builtin://scion/") {
		t.Errorf("%s %q SourceURL = %q, want builtin://scion/... prefix", r.Kind, r.Name, r.SourceURL)
	}
}

func assertFileReadable(t *testing.T, r BundledResource, name string) {
	t.Helper()
	path := name
	if r.Root != "" && r.Root != "." {
		path = r.Root + "/" + name
	}
	data, err := fs.ReadFile(r.FS, path)
	if err != nil {
		t.Errorf("%s %q: cannot read %q: %v", r.Kind, r.Name, path, err)
		return
	}
	if len(data) == 0 {
		t.Errorf("%s %q: %q is empty", r.Kind, r.Name, path)
	}
}
