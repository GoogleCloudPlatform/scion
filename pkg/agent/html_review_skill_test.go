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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/resources"
)

func TestHTMLReviewSkillProvisioningAndDisablement(t *testing.T) {
	const skillsDir = ".claude/skills"
	runInject := func(t *testing.T, agentHome string, htmlOn bool) {
		t.Helper()
		var expOn func(string) bool
		if htmlOn {
			expOn = onlyOn(experiments.ArtifactsHTMLReviews)
		} else {
			expOn = onlyOn()
		}
		if err := injectPlatformSkills(
			resources.PlatformSkillsFS(),
			agentHome,
			skillsDir,
			workspaceSkillsInjectionContext{ExperimentOn: expOn},
		); err != nil {
			t.Fatalf("injectPlatformSkills(htmlOn=%v): %v", htmlOn, err)
		}
	}

	assertStarterFilesExist := func(t *testing.T, skillDir string) {
		t.Helper()
		for _, rel := range []string{
			"html-review/scion-review.css",
			"html-review/scion-review-helper.js",
			"html-review/scion-review.json",
			"html-review/index.html",
			"html-review/details.html",
			"html-review/kits/report.css",
			"html-review/kits/dashboard.css",
			"html-review/kits/editorial.css",
		} {
			if _, err := os.Stat(filepath.Join(skillDir, rel)); err != nil {
				t.Errorf("expected starter asset %s to exist: %v", rel, err)
			}
		}
	}

	t.Run("fresh-off", func(t *testing.T) {
		home := t.TempDir()
		runInject(t, home, false)
		skillDir := filepath.Join(home, skillsDir, "scion-artifacts")
		assertStarterFilesExist(t, skillDir)
		if _, err := os.Stat(filepath.Join(skillDir, "references", "html-review.md")); !os.IsNotExist(err) {
			t.Fatalf("expected references/html-review.md to be omitted when flag is off, err=%v", err)
		}
		raw, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
		if err != nil {
			t.Fatalf("read SKILL.md: %v", err)
		}
		text := string(raw)
		fm := parseSkillFrontmatter(raw)
		if fm.Name != "scion-artifacts" || fm.Description == "" {
			t.Fatalf("frontmatter name=%q description=%q; want valid frontmatter", fm.Name, fm.Description)
		}
		if strings.Contains(strings.ToLower(fm.Description), "review-ready") {
			t.Errorf("SKILL.md description should not mention review-ready HTML when flag is off: %q", fm.Description)
		}
		for _, forbidden := range []string{
			"experiment_descriptions",
			"scion:experiment",
			"scion:end-experiment",
			"Interactive reviews for HTML artifacts",
			"Review-ready HTML",
			"html-review/",
			"scion-review-helper.js",
			"scion-review.json",
			"data-review-id",
			"references/html-review.md",
		} {
			if strings.Contains(text, forbidden) {
				t.Errorf("SKILL.md should omit %q when hub.artifacts_html_reviews is off", forbidden)
			}
		}
		// Ordinary HTML publishing guidance still works when reviews are off.
		for _, want := range []string{
			"--entry index.html",
			"sandboxed frame",
			"relative path",
			"scion artifact view scion://artifact/<id> --check",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("SKILL.md should keep ordinary HTML publishing guidance %q when reviews are off", want)
			}
		}
	})

	t.Run("fresh-on-then-disabled", func(t *testing.T) {
		home := t.TempDir()
		runInject(t, home, true)
		skillDir := filepath.Join(home, skillsDir, "scion-artifacts")
		assertStarterFilesExist(t, skillDir)

		if _, err := os.Stat(filepath.Join(skillDir, "references", "html-review.md")); err != nil {
			t.Fatalf("expected references/html-review.md when flag is on: %v", err)
		}
		rawOn, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
		if err != nil {
			t.Fatalf("read SKILL.md: %v", err)
		}
		textOn := string(rawOn)
		fm := parseSkillFrontmatter(rawOn)
		if fm.Name != "scion-artifacts" || fm.Description == "" {
			t.Fatalf("frontmatter name=%q description=%q; want valid frontmatter", fm.Name, fm.Description)
		}
		if !strings.Contains(strings.ToLower(fm.Description), "review-ready html") {
			t.Errorf("SKILL.md description should mention review-ready HTML when flag is on: %q", fm.Description)
		}
		for _, forbidden := range []string{
			"experiment_descriptions",
			"scion:experiment",
			"scion:end-experiment",
			"resources/platform_skills/",
			"pkg/artifacts/testdata/",
			"web/src/",
		} {
			if strings.Contains(textOn, forbidden) {
				t.Errorf("installed SKILL.md must not contain %q", forbidden)
			}
		}
		normalized := strings.Join(strings.Fields(textOn), " ")
		for _, want := range []string{
			"Interactive reviews for HTML artifacts",
			"html-review/",
			"by default",
			"view-only",
			"./scion-review-helper.js",
			"publish the whole folder",
			"data-review-id",
			"scion-review.json",
			"follow elements across versions",
			"scion-app-helper.js",
			"never load both",
			"references/html-review.md",
		} {
			if !strings.Contains(normalized, want) {
				t.Errorf("installed SKILL.md (reviews on) missing %q", want)
			}
		}

		// Disable flag and re-provision the same agent home.
		// injectPlatformSkills does not overwrite or delete an already-installed
		// skill directory; previously installed files remain inert on disk and
		// re-provisioning succeeds without error.
		runInject(t, home, false)
		assertStarterFilesExist(t, skillDir)
		if _, err := os.Stat(filepath.Join(skillDir, "references", "html-review.md")); err != nil {
			t.Fatalf("expected previously installed references/html-review.md to remain on existing home: %v", err)
		}
	})
}

func TestHTMLReviewTestdataMatchesEmbeddedKit(t *testing.T) {
	files := []string{
		"scion-review-helper.js",
		"scion-review.css",
		"scion-review.json",
		"index.html",
		"details.html",
	}
	for _, name := range files {
		resPath := filepath.Join("..", "..", "resources", "platform_skills", "scion-artifacts", "html-review", name)
		tdPath := filepath.Join("..", "artifacts", "testdata", "html-review", name)
		want, err := os.ReadFile(resPath)
		if err != nil {
			t.Fatalf("read resource %s: %v", resPath, err)
		}
		got, err := os.ReadFile(tdPath)
		if err != nil {
			t.Fatalf("read testdata %s: %v", tdPath, err)
		}
		if string(got) != string(want) {
			t.Fatalf("testdata %s drifted from %s; keep them identical", tdPath, resPath)
		}
	}
}
