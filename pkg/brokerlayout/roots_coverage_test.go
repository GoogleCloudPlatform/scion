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

package brokerlayout

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// expectedPolicyPrivateStateCallSites pins every non-test production Go file
// that references scionfs.PolicyPrivateState (excluding pkg/scionfs/scionfs.go
// where it is defined). Each entry maps a slash-normalized repo-relative path
// to the privateStateRoots entries it traverses under <globalDir>, or nil when
// the call site targets paths strictly outside <globalDir> (e.g., container-
// local state).
//
// If this test fails because you added a new PolicyPrivateState call site:
//  1. Verify every directory traversed under <globalDir> is covered by
//     privateStateRoots (pkg/brokerlayout/types.go) and scan_unix.go.
//  2. Add the file and its mapped roots (or nil with a comment if outside
//     <globalDir>) to this table.
var expectedPolicyPrivateStateCallSites = map[string][]string{
	"pkg/agent/agent_config_file_unix.go":           {"project-configs", "agents"},
	"pkg/agent/hoststate_unix.go":                   {".", "project-configs", "agents"},
	"pkg/agent/rerender.go":                         {"project-configs", "agents"},
	"pkg/agent/run.go":                              {"project-configs", "agents"},
	"pkg/agentcache/cache.go":                       {".", "cache"},
	"pkg/brokerlayout/apply_unix.go":                {".", "broker-workspaces", "project-configs", "projects"},
	"pkg/config/project_marker.go":                  {".", "project-configs"},
	"pkg/config/remote_templates.go":                {"cache"},
	"pkg/config/scionfs_helpers.go":                 {".", "project-configs", "broker-workspaces", "projects", "agents", "cache"},
	"pkg/config/shared_dirs.go":                     {"project-configs"},
	"pkg/config/workspace_records.go":               {"broker-workspaces"},
	"pkg/harness/auth.go":                           {"project-configs", "agents"},
	"pkg/hub/admin_settings.go":                     {"."},
	"pkg/hub/admin_settings_db_unpersisted.go":      {"."},
	"pkg/hub/handlers_integrations.go":              {"."},
	"pkg/hub/handlers_projects_core.go":             {".", "projects", "project-configs"},
	"pkg/hub/system_handlers.go":                    {".", "harness-configs"},
	"pkg/plugin/discovery.go":                       {"plugins"},
	"pkg/runtimebroker/handlers.go":                 {"project-configs", "agents", "broker-workspaces"},
	"pkg/runtimebroker/launch_marker.go":            {".", "project-configs", "launch-markers"},
	"pkg/runtimebroker/start_context.go":            {".", "project-configs"},
	"pkg/sciontool/hooks/handlers/session_state.go": nil, // outside <globalDir> (container-local session state)
}

func TestPrivateStateRootsCoverCallSites(t *testing.T) {
	repoRoot := filepath.Clean(filepath.Join("..", ".."))
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		t.Fatalf("failed to locate repo root at %s: %v", repoRoot, err)
	}

	knownRoots := make(map[string]bool, len(privateStateRoots))
	for _, r := range privateStateRoots {
		knownRoots[r.Root] = true
	}
	for file, roots := range expectedPolicyPrivateStateCallSites {
		for _, r := range roots {
			if !knownRoots[r] {
				t.Errorf("expectedPolicyPrivateStateCallSites[%q] references unknown root %q not in privateStateRoots", file, r)
			}
		}
	}

	fset := token.NewFileSet()
	found := make(map[string]bool)
	for _, top := range []string{"pkg", "cmd"} {
		topPath := filepath.Join(repoRoot, top)
		err := filepath.WalkDir(topPath, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				name := d.Name()
				if name == ".git" || name == "vendor" || name == "node_modules" || name == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(repoRoot, p)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			if relSlash == "pkg/scionfs/scionfs.go" {
				return nil
			}

			fileAST, parseErr := parser.ParseFile(fset, p, nil, 0)
			if parseErr != nil {
				return parseErr
			}
			ast.Inspect(fileAST, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == "PolicyPrivateState" {
					found[relSlash] = true
					return false
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", top, err)
		}
	}

	var unexpected []string
	for f := range found {
		if _, ok := expectedPolicyPrivateStateCallSites[f]; !ok {
			unexpected = append(unexpected, f)
		}
	}
	sort.Strings(unexpected)
	if len(unexpected) > 0 {
		t.Errorf("production files reference PolicyPrivateState without being registered in expectedPolicyPrivateStateCallSites (update privateStateRoots and scan_unix.go if under <globalDir>): %v", unexpected)
	}

	var stale []string
	for f := range expectedPolicyPrivateStateCallSites {
		if !found[f] {
			stale = append(stale, f)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		t.Errorf("stale entries in expectedPolicyPrivateStateCallSites no longer reference PolicyPrivateState: %v", stale)
	}
}
