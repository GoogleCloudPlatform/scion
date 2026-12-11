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

package resources_test

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/resources"
)

func TestTriggerSkill_ValidateDryRunFlagPhrasing(t *testing.T) {
	raw, err := fs.ReadFile(resources.PlatformSkillsFS(), "scion-triggers/SKILL.md")
	if err != nil {
		t.Fatalf("reading embedded scion-triggers/SKILL.md: %v", err)
	}
	content := string(raw)
	const want = "same match flags as `trigger create`"
	if !strings.Contains(content, want) {
		t.Errorf("scion-triggers/SKILL.md should contain %q", want)
	}
	const stale = "(same flags as `trigger create`"
	if strings.Contains(content, stale) {
		t.Errorf("scion-triggers/SKILL.md still contains imprecise phrasing %q", stale)
	}
}
