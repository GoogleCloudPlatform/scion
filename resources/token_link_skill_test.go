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
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"gopkg.in/yaml.v3"
)

// TestAccessTokenLinkSkill_ScopeVocabularyMatchesRegistry parses every
// scope/alias ID referenced in scion-access-token-link/references/scopes.md
// and asserts that each one exists in permissions.UATScopeOptions /
// permissions.UATManageAliases, and that documented manage-alias expansions
// stay aligned with permissions.UATManageScopesFor.
func TestAccessTokenLinkSkill_ScopeVocabularyMatchesRegistry(t *testing.T) {
	skillFS := PlatformSkillsFS()

	skillRaw, err := fs.ReadFile(skillFS, "scion-access-token-link/SKILL.md")
	if err != nil {
		t.Fatalf("read SKILL.md: %v", err)
	}
	skillText := strings.ReplaceAll(string(skillRaw), "\r\n", "\n")
	if !strings.HasPrefix(skillText, "---\n") {
		t.Fatalf("SKILL.md missing YAML frontmatter")
	}
	endFM := strings.Index(skillText[4:], "\n---\n")
	if endFM < 0 {
		t.Fatalf("SKILL.md frontmatter not terminated")
	}
	var fm struct {
		Name       string `yaml:"name"`
		InjectWhen string `yaml:"inject_when"`
	}
	if err := yaml.Unmarshal([]byte(skillText[4:4+endFM]), &fm); err != nil {
		t.Fatalf("parse SKILL.md frontmatter: %v", err)
	}
	if fm.Name != "scion-access-token-link" {
		t.Errorf("SKILL.md name = %q, want %q", fm.Name, "scion-access-token-link")
	}
	if fm.InjectWhen != "hub_enabled" {
		t.Errorf("SKILL.md inject_when = %q, want %q", fm.InjectWhen, "hub_enabled")
	}

	scopesRaw, err := fs.ReadFile(skillFS, "scion-access-token-link/references/scopes.md")
	if err != nil {
		t.Fatalf("read references/scopes.md: %v", err)
	}
	scopesText := string(scopesRaw)

	validOptions := make(map[string]bool)
	for _, opt := range permissions.UATScopeOptions(true) {
		validOptions[opt.UATScope] = true
	}

	scopeTokenRe := regexp.MustCompile("`([a-z][a-z0-9_]*:[A-Za-z][A-Za-z0-9_]*)`")
	// Keep in sync with SCOPE_ID_PATTERN in web/src/components/shared/token-prefill.ts.
	clientScopeIDRe := regexp.MustCompile(`^[a-z][a-z0-9_.-]*:[A-Za-z][A-Za-z0-9_.-]*$`)
	matches := scopeTokenRe.FindAllStringSubmatch(scopesText, -1)
	if len(matches) == 0 {
		t.Fatalf("no scope tokens found in references/scopes.md")
	}

	seen := make(map[string]bool)
	for _, m := range matches {
		id := m[1]
		if seen[id] {
			continue
		}
		seen[id] = true
		if !validOptions[id] {
			t.Errorf("references/scopes.md references unknown or unoffered UAT scope/alias %q", id)
		}
		if !clientScopeIDRe.MatchString(id) {
			t.Errorf("references/scopes.md scope/alias %q does not match client SCOPE_ID_PATTERN", id)
		}
	}

	// Verify every manage alias in permissions.UATManageAliases is documented
	// in the Manage Aliases table with the exact live expansion.
	aliasRowRe := regexp.MustCompile("(?m)^\\|\\s*`([a-z][a-z0-9_]*:manage)`\\s*\\|([^|]+)\\|")
	aliasRows := aliasRowRe.FindAllStringSubmatch(scopesText, -1)
	documentedAliases := make(map[string][]string, len(aliasRows))
	for _, row := range aliasRows {
		aliasID := row[1]
		colMatches := scopeTokenRe.FindAllStringSubmatch(row[2], -1)
		var members []string
		for _, cm := range colMatches {
			members = append(members, cm[1])
		}
		sort.Strings(members)
		documentedAliases[aliasID] = members
	}

	for alias, resource := range permissions.UATManageAliases {
		got, ok := documentedAliases[alias]
		if !ok {
			t.Errorf("manage alias %q missing from references/scopes.md Manage Aliases table", alias)
			continue
		}
		want := permissions.UATManageScopesFor(resource)
		if !slices.Equal(got, want) {
			t.Errorf("manage alias %q documented expansion = %v, want %v", alias, got, want)
		}
	}
}
