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
			"by default unless the user asks for a view-only page",
			"by default** unless the user asks for a view-only page",
			"./scion-review-helper.js",
			"publish the whole folder",
			"data-review-id",
			"scion-review.json",
			"follow elements across versions",
			"references/html-review.md",
		} {
			if !strings.Contains(normalized, want) {
				t.Errorf("installed SKILL.md (reviews on) missing %q", want)
			}
		}
		if strings.Contains(textOn, "scion-app-helper.js") {
			t.Errorf("installed SKILL.md must not mention scion-app-helper.js when hub.artifacts_apps is off")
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

func TestHTMLReviewSkillProvisioning_FlagCombinations(t *testing.T) {
	const skillsDir = ".claude/skills"
	combos := []struct {
		name      string
		reviewsOn bool
		appsOn    bool
	}{
		{"reviews-off_apps-off", false, false},
		{"reviews-on_apps-off", true, false},
		{"reviews-off_apps-on", false, true},
		{"reviews-on_apps-on", true, true},
	}

	for _, tc := range combos {
		t.Run(tc.name, func(t *testing.T) {
			var enabled []string
			if tc.reviewsOn {
				enabled = append(enabled, experiments.ArtifactsHTMLReviews)
			}
			if tc.appsOn {
				enabled = append(enabled, experiments.ArtifactsApps)
			}
			home := t.TempDir()
			if err := injectPlatformSkills(
				resources.PlatformSkillsFS(),
				home,
				skillsDir,
				workspaceSkillsInjectionContext{ExperimentOn: onlyOn(enabled...)},
			); err != nil {
				t.Fatalf("injectPlatformSkills(%s): %v", tc.name, err)
			}
			raw, err := os.ReadFile(filepath.Join(home, skillsDir, "scion-artifacts", "SKILL.md"))
			if err != nil {
				t.Fatalf("read SKILL.md: %v", err)
			}
			text := string(raw)
			normalized := strings.Join(strings.Fields(text), " ")

			// Verify no empty list items or orphan bullets in any combination.
			lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
			inFence := false
			for i, line := range lines {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "```") {
					inFence = !inFence
					continue
				}
				if inFence {
					continue
				}
				if trimmed == "-" || trimmed == "*" || trimmed == "+" {
					t.Errorf("line %d is an empty list item: %q", i+1, line)
				}
			}

			if tc.reviewsOn {
				if !strings.Contains(normalized, "by default** unless the user asks for a view-only page") {
					t.Errorf("expected default review framing when reviews are on")
				}
			} else {
				if strings.Contains(text, "Interactive reviews for HTML artifacts") || strings.Contains(text, "Review-ready HTML (default)") {
					t.Errorf("unexpected HTML review instructions when reviews are off")
				}
			}

			if tc.appsOn {
				for _, want := range []string{
					"Interactive artifact apps",
					"load only this combined `scion-app-helper.js` and never load `scion-review-helper.js` alongside it",
				} {
					if !strings.Contains(normalized, want) {
						t.Errorf("expected %q when apps are on", want)
					}
				}
			} else {
				if strings.Contains(text, "scion-app-helper.js") || strings.Contains(text, "Interactive artifact apps") {
					t.Errorf("unexpected interactive app instructions when apps are off")
				}
			}
		})
	}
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
