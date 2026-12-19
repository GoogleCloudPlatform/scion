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
		if strings.Contains(string(raw), "Interactive reviews for HTML artifacts") {
			t.Fatalf("SKILL.md should omit HTML review section when flag is off")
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
		if !strings.Contains(string(rawOn), "Interactive reviews for HTML artifacts") {
			t.Fatalf("SKILL.md should include HTML review section when flag is on")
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
