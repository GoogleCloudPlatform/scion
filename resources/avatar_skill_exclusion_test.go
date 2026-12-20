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
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAvatarFamilySkillExcludedFromDefaultPlatformSkills(t *testing.T) {
	skillsFS := PlatformSkillsFS()

	if _, err := fs.Stat(skillsFS, "avatar-family"); err == nil {
		t.Fatal("avatar-family skill must not be embedded in resources/platform_skills/")
	}

	err := fs.WalkDir(skillsFS, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if strings.Contains(strings.ToLower(p), "avatar-family") {
			t.Errorf("unexpected avatar-family path %q in default platform skills bundle", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking PlatformSkillsFS: %v", err)
	}

	// Verify the opt-in authoring skill lives under extra-skills/avatar-family/.
	optInRoot := filepath.Join("..", "extra-skills", "avatar-family")
	for _, rel := range []string{
		"SKILL.md",
		filepath.Join("references", "manifest-schema.md"),
		filepath.Join("scripts", "validate-pack.mjs"),
		filepath.Join("scripts", "render-preview.mjs"),
	} {
		full := filepath.Join(optInRoot, rel)
		info, statErr := os.Stat(full)
		if statErr != nil || info.IsDir() {
			t.Errorf("expected opt-in avatar-family file at %q: err=%v", full, statErr)
		}
	}
}
