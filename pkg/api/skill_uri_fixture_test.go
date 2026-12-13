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

package api

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var updateSkillURIFixture = flag.Bool("update-skill-uri-fixture", false, "regenerate pkg/api/testdata/skill_uri_normalize_fixture.json")

type skillURIFixtureCase struct {
	Input         string `json:"input"`
	MultiProvider bool   `json:"multiProvider"`
	Canonical     string `json:"canonical,omitempty"`
	ErrorClass    string `json:"errorClass,omitempty"`
}

type skillURIFixture struct {
	Cases []skillURIFixtureCase `json:"cases"`
}

func classifySkillURINormalizeError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "must not be empty"):
		return "empty"
	case strings.Contains(msg, "scion:// is not a supported scheme"):
		return "scion_scheme"
	case strings.Contains(msg, NestedGitLabGroupHint):
		return "nested_gitlab_delimiter"
	case strings.Contains(msg, "unsupported scheme"):
		return "unsupported_scheme"
	default:
		return "invalid_uri"
	}
}

func buildSkillURIFixture() skillURIFixture {
	type inputSpec struct {
		input         string
		multiProvider bool
	}
	inputs := []inputSpec{
		// Empty & special schemes
		{"", true},
		{"   ", false},
		{"scion://my-skill", true},
		{"skill://scion/global/my-skill", true},
		{"bare-skill", false},
		// GitHub (flag off and on)
		{"gh://acme/repo/my-skill", false},
		{"gh://acme/repo/my-skill@main?token=GITHUB_TOKEN", true},
		{"gh://acme/repo/.claude/skills/triage@0123456789abcdef0123456789abcdef01234567", false},
		{"gh://acme/repo/.claude/skills/triage@release/v1.2", true},
		{"gh://acme/repo/.claude/skills/triage?token=GITHUB_TOKEN", true},
		{"gh://acme/repo/skills/triage@main", true},
		{"gh://acme/repo/Skills/triage@main", true},
		{"GH://acme/repo/.claude/skills/triage@main", false},
		{"gh://acme/repo/.claude/../secret", true},
		{"gh://acme/repo/.claude/./triage", true},
		{"gh://acme/repo//triage", true},
		{"gh://acme/repo/.claude/skills/triage/", true},
		{"gh://acme/repo/.claude\\skills/triage", true},
		{"gh://acme/repo/a@b/skills/triage@main", true},
		{"gh://acme/repo/.claude:bad/skills/triage", true},
		{"gh://acme/repo/ .claude/skills/triage", true},
		{"gh://acme/repo/" + strings.Repeat("a/", 16) + "triage", true},
		{"gh://acme/repo/triage@" + strings.Repeat("é", 128), true},
		{"https://github.com/acme/repo/tree/main/skills/my-skill", false},
		{"https://github.com/acme/repo/blob/main/skills/my-skill/SKILL.md", true},
		{"https://github.com/acme/repo/tree/main/custom/dir?token=GH_ACME", true},
		{"gh://acme/repo", true},
		{"gh://acme/repo/my-skill?token=bad_lower", true},
		// GitLab (flag on)
		{"gl://group/project/my-skill", true},
		{"gl://group/project/my-skill@main?token=GITLAB_TOKEN", true},
		{"gl://group/sub/project//my-skill@v1.0?token=GL_GROUP", true},
		{"gl://group/project//my-skill", true},
		{"gl://group/sub/project/my-skill", true},
		{"gl://group/sub/project//a/b", true},
		{"gl://group/project/my-skill#frag", true},
		{"https://gitlab.com/group/project/-/tree/main/skills/my-skill", true},
		{"https://gitlab.com/group/sub/project/-/tree/main/skills/my-skill?ref_type=heads", true},
		{"https://gitlab.com/group/sub/project/-/blob/main/skills/my-skill/SKILL.md?token=GL_TOK", true},
		{"https://gitlab.com/group/sub/project/-/tree/main/custom/dir", true},
		{"https://gitlab.com/g/p/-/tree/feat%2Fx/skills/s", true},
		{"https://gitlab.com/g/p/-/tree/main/a/%2e%2e/c", true},
		{"https://gitlab.com/g/p/-/tree/main/a%2Fb/c", true},
		{"https://oauth2:tok@gitlab.com/group/project/-/tree/main/skills/my-skill", true},
		{"https://gitlab.com:8443/group/project/-/tree/main/skills/my-skill", true},
		{"https://gitlab.com/group/project/-/tree/main/skills/my-skill#frag", true},
		// Azure DevOps (flag on)
		{"ado://org/proj/repo/my-skill", true},
		{"ado://org/proj/repo/my-skill@main?token=AZURE_DEVOPS_EXT_PAT", true},
		{"ado://org/proj/my-skill", true},
		{"https://dev.azure.com/org/proj/_git/repo?path=/skills/my-skill&version=GBmain", true},
		{"https://dev.azure.com/org/proj/_git/repo?path=/skills/my-skill&version=GTv1.2.3&token=ADO_TOK", true},
		{"https://dev.azure.com/org/proj/_git/repo?path=/skills/my-skill&version=GCa1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2", true},
		{"https://acme.visualstudio.com/proj/_git/repo?path=/skills/my-skill", true},
		{"https://acme.visualstudio.com/DefaultCollection/proj/_git/repo?path=/skills/my-skill", true},
		{"https://dev.azure.com/org/My%20Project/_git/repo?path=/other/x", true},
		{"https://dev.azure.com/org/My%20Project/_git/repo?path=/skills/my-skill&version=GBmain", true},
		{"https://dev.azure.com/org/proj/_git/repo?path=/custom/caf%C3%A9%20c%2B%2B%20%26%20co&version=GBmain&token=ADO_TOK", true},
		{"https://dev.azure.com/org/a/../proj/_git/repo?path=/skills/my-skill", true},
		{"https://dev.azure.com/org/proj/_git/repo", true},
		{"https://dev.azure.com/org/proj/_git/repo?path=/skills/my-skill&version=INVALID", true},
		// Bitbucket (flag on)
		{"bb://ws/repo/my-skill", true},
		{"bb://ws/repo/my-skill@main?token=BITBUCKET_TOKEN", true},
		{"bb://ws/my-skill", true},
		{"https://bitbucket.org/ws/repo/src/main/skills/my-skill", true},
		{"https://bitbucket.org/ws/repo.git/src/main/skills/my-skill?token=BB_TOK", true},
		{"https://bitbucket.org/ws/repo/src/main/custom/dir", true},
		{"https://bitbucket.org/ws/repo/src/main/a%2Fb", true},
		{"https://bitbucket.org/ws/repo/src/main/skills/my-skill?foo=bar", true},
		// Multi-provider disabled (flag off)
		{"gl://group/project/my-skill", false},
		{"ado://org/proj/repo/my-skill", false},
		{"bb://ws/repo/my-skill", false},
		{"https://gitlab.com/group/project/-/tree/main/skills/my-skill", false},
		{"https://dev.azure.com/org/proj/_git/repo?path=/skills/my-skill&version=GBmain", false},
		{"https://bitbucket.org/ws/repo/src/main/skills/my-skill", false},
	}

	cases := make([]skillURIFixtureCase, 0, len(inputs))
	for _, spec := range inputs {
		canonical, err := NormalizeSkillURIWithMultiProvider(spec.input, spec.multiProvider)
		if err != nil {
			cases = append(cases, skillURIFixtureCase{
				Input:         spec.input,
				MultiProvider: spec.multiProvider,
				ErrorClass:    classifySkillURINormalizeError(err),
			})
		} else {
			cases = append(cases, skillURIFixtureCase{
				Input:         spec.input,
				MultiProvider: spec.multiProvider,
				Canonical:     canonical,
			})
		}
	}
	return skillURIFixture{Cases: cases}
}

// TestWebSkillURIFixtureParity pins pkg/api/testdata/skill_uri_normalize_fixture.json
// to NormalizeSkillURIWithMultiProvider so the web skills-panel normalizer stays
// aligned with the backend.
func TestWebSkillURIFixtureParity(t *testing.T) {
	fixturePath := filepath.Join("testdata", "skill_uri_normalize_fixture.json")
	want, err := json.MarshalIndent(buildSkillURIFixture(), "", "  ")
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	want = append(want, '\n')

	if *updateSkillURIFixture {
		if err := os.MkdirAll(filepath.Dir(fixturePath), 0o755); err != nil {
			t.Fatalf("mkdir testdata: %v", err)
		}
		if err := os.WriteFile(fixturePath, want, 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		return
	}

	got, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read %s: %v (run `go test -buildvcs=false ./pkg/api -run TestWebSkillURIFixtureParity -update-skill-uri-fixture`)", fixturePath, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is out of date with pkg/api; run `go test -buildvcs=false ./pkg/api -run TestWebSkillURIFixtureParity -update-skill-uri-fixture` and sync web/src/components/shared/injected-skills-panel.ts", fixturePath)
	}
}
