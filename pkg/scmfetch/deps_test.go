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

package scmfetch_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestLeafPackageDependencies enforces design §9 (Structural):
// pkg/scm, pkg/scmauth, pkg/scmfetch, and pkg/githubfetch must not import
// anything from pkg/config, pkg/agent, or pkg/hub, and pkg/scm must not import
// pkg/scmauth or pkg/scmfetch.
func TestLeafPackageDependencies(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	const modPrefix = "github.com/GoogleCloudPlatform/scion/"
	forbiddenAll := []string{
		modPrefix + "pkg/config",
		modPrefix + "pkg/agent",
		modPrefix + "pkg/hub",
	}

	checks := []struct {
		pkg       string
		forbidden []string
	}{
		{
			pkg: "./pkg/scm",
			forbidden: append(append([]string(nil), forbiddenAll...),
				modPrefix+"pkg/scmauth",
				modPrefix+"pkg/scmfetch",
			),
		},
		{
			pkg: "./pkg/scmauth",
			forbidden: append(append([]string(nil), forbiddenAll...),
				modPrefix+"pkg/scmfetch",
			),
		},
		{
			pkg:       "./pkg/scmfetch",
			forbidden: forbiddenAll,
		},
		{
			pkg:       "./pkg/githubfetch",
			forbidden: forbiddenAll,
		},
	}

	for _, tc := range checks {
		t.Run(tc.pkg, func(t *testing.T) {
			cmd := exec.Command("go", "list", "-buildvcs=false", "-f", `{{join .Deps "\n"}}`, tc.pkg)
			cmd.Dir = repoRoot
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("go list %s failed: %v\n%s", tc.pkg, err, string(out))
			}
			for _, dep := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				dep = strings.TrimSpace(dep)
				if dep == "" {
					continue
				}
				for _, bad := range tc.forbidden {
					if dep == bad || strings.HasPrefix(dep, bad+"/") {
						t.Errorf("%s transitively imports forbidden package %s", tc.pkg, dep)
					}
				}
			}
		})
	}
}
