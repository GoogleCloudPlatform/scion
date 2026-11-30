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

package bitbucketfetch_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestLeafPackageDependencies verifies pkg/bitbucketfetch and its fake package
// remain leaf packages importing nothing from pkg/config, pkg/agent, or pkg/hub.
func TestLeafPackageDependencies(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	const modPrefix = "github.com/GoogleCloudPlatform/scion/"
	forbidden := []string{
		modPrefix + "pkg/config",
		modPrefix + "pkg/agent",
		modPrefix + "pkg/hub",
	}

	for _, pkg := range []string{"./pkg/bitbucketfetch", "./pkg/bitbucketfetch/bitbucketfake"} {
		t.Run(pkg, func(t *testing.T) {
			cmd := exec.Command("go", "list", "-buildvcs=false", "-f", `{{join .Deps "\n"}}`, pkg)
			cmd.Dir = repoRoot
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("go list %s failed: %v\n%s", pkg, err, string(out))
			}
			for _, dep := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				dep = strings.TrimSpace(dep)
				if dep == "" {
					continue
				}
				for _, bad := range forbidden {
					if dep == bad || strings.HasPrefix(dep, bad+"/") {
						t.Errorf("%s transitively imports forbidden package %s", pkg, dep)
					}
				}
			}
		})
	}
}
