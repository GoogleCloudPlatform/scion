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

package hub

import (
	"fmt"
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

// forbiddenAuthzHubIdentityTypes lists the exact names of hub-owned identity
// types (design §3.3.3) that non-test authz files must never name. Authz
// classifies and mints them exclusively through hubdeps.IdentityClassifier and
// hubdeps.AgentIdentities so that hub-local attestation markers cannot drift
// across the package boundary.
var forbiddenAuthzHubIdentityTypes = map[string]bool{
	"DevUser":                        true,
	"agentIdentityWrapper":           true,
	"AgentTokenClaims":               true,
	"storedAgentIdentity":            true,
	"peerAgentIdentity":              true,
	"explainAgentIdentity":           true,
	"FederatedUserIdentity":          true,
	"FederatedAgentIdentity":         true,
	"FederatedServiceIdentity":       true,
	"VisitorIdentity":                true,
	"brokerIdentityImpl":             true,
	"explicitIdentityClassification": true,
	// Hub's seam adapter, its bundle, hub clamp wrappers, and hub constructors:
	// authz receives seams through its constructor and fails closed on a nil
	// one; it must never reach for the hub implementation (design §3.3.2,
	// "never default to hub").
	"baseDeps":                     true,
	"hubSeams":                     true,
	"hubClampBindingsForUser":      true,
	"hubClampTestIdentityBindings": true,
	"newAuthzServiceWith":          true,
	"NewAuthzService":              true,
}

// TestAuthzFreeOfHubIdentityTypes ensures that no non-test authz production
// file (pkg/hub/authz*.go or pkg/hub/internal/authz/*.go) names any hub-owned
// identity type from design §3.3.3.
func TestAuthzFreeOfHubIdentityTypes(t *testing.T) {
	root := noHubTypesFindRepoRoot(t)

	violations, filesScanned, err := scanTreeForAuthzHubTypes(root)
	if err != nil {
		t.Fatalf("scanning authz files from %s: %v", root, err)
	}
	if filesScanned == 0 {
		t.Fatal("authz-free-of-hub-types guard scanned 0 authz production files")
	}
	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("authz files must not name hub-owned identity types:\n%s", strings.Join(violations, "\n"))
	}

	t.Run("self_test", func(t *testing.T) {
		cases := []struct {
			name    string
			files   map[string]string
			wantErr bool
		}{
			{
				name: "clean_authz_and_hub_file_passes",
				files: map[string]string{
					"pkg/hub/authz_clean.go": `package hub
func ok(id Identity) bool { return id != nil }
`,
					"pkg/hub/deps_base.go": `package hub
func hubSide(id Identity) bool { _, ok := id.(*DevUser); return ok }
`,
				},
				wantErr: false,
			},
			{
				name: "planted_dev_user_type_assertion",
				files: map[string]string{
					"pkg/hub/authz_planted.go": `package hub
func bad(id Identity) bool { _, ok := id.(*DevUser); return ok }
`,
				},
				wantErr: true,
			},
			{
				name: "planted_stored_agent_literal",
				files: map[string]string{
					"pkg/hub/authz_planted.go": `package hub
func bad() any { return &storedAgentIdentity{} }
`,
				},
				wantErr: true,
			},
			{
				name: "planted_agent_identity_wrapper_param",
				files: map[string]string{
					"pkg/hub/authz_planted.go": `package hub
func bad(id *agentIdentityWrapper) {}
`,
				},
				wantErr: true,
			},
			{
				name: "planted_base_deps_default_in_authz",
				files: map[string]string{
					"pkg/hub/authz_planted.go": `package hub
func bad() any { return baseDeps{} }
`,
				},
				wantErr: true,
			},
			{
				name: "planted_hub_seams_in_authz",
				files: map[string]string{
					"pkg/hub/authz_planted.go": `package hub
func bad() any { return hubSeams() }
`,
				},
				wantErr: true,
			},
			{
				name: "planted_hub_clamp_bindings_for_user_in_authz",
				files: map[string]string{
					"pkg/hub/authz_planted.go": `package hub
func bad() any { return hubClampBindingsForUser }
`,
				},
				wantErr: true,
			},
			{
				name: "planted_hub_clamp_test_identity_bindings_in_authz",
				files: map[string]string{
					"pkg/hub/authz_planted.go": `package hub
func bad() any { return hubClampTestIdentityBindings }
`,
				},
				wantErr: true,
			},
			{
				name: "planted_new_authz_service_with_in_authz",
				files: map[string]string{
					"pkg/hub/authz_planted.go": `package hub
func bad() any { return newAuthzServiceWith(nil, nil, authzWiring{}) }
`,
				},
				wantErr: true,
			},
			{
				name: "planted_new_authz_service_in_authz",
				files: map[string]string{
					"pkg/hub/authz_planted.go": `package hub
func bad() any { return NewAuthzService(nil, nil) }
`,
				},
				wantErr: true,
			},
			{
				name: "base_deps_in_hub_adapter_file_passes",
				files: map[string]string{
					"pkg/hub/authz_clean.go": `package hub
func clean(id Identity) bool { return id != nil }
`,
					"pkg/hub/deps_accessconstraint.go": `package hub
func ok() any { return baseDeps{} }
`,
				},
				wantErr: false,
			},
			{
				name: "planted_visitor_in_internal_authz",
				files: map[string]string{
					"pkg/hub/internal/authz/check.go": `package authz
func bad(id any) bool { _, ok := id.(*VisitorIdentity); return ok }
`,
				},
				wantErr: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tmp := t.TempDir()
				for rel, content := range tc.files {
					full := filepath.Join(tmp, filepath.FromSlash(rel))
					if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
						t.Fatalf("mkdir %s: %v", full, err)
					}
					if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
						t.Fatalf("write %s: %v", full, err)
					}
				}
				got, scanned, err := scanTreeForAuthzHubTypes(tmp)
				if err != nil {
					t.Fatalf("scan synthetic tree: %v", err)
				}
				if scanned == 0 {
					t.Fatal("synthetic tree scanned 0 authz files")
				}
				if tc.wantErr && len(got) == 0 {
					t.Fatalf("expected violation for %s, got none", tc.name)
				}
				if !tc.wantErr && len(got) > 0 {
					t.Fatalf("expected no violations for %s, got:\n%s", tc.name, strings.Join(got, "\n"))
				}
			})
		}
	})
}

func isAuthzProdFile(relSlash string) bool {
	if !strings.HasSuffix(relSlash, ".go") || strings.HasSuffix(relSlash, "_test.go") {
		return false
	}
	dir := filepath.ToSlash(filepath.Dir(relSlash))
	base := filepath.Base(relSlash)
	if dir == "pkg/hub" && strings.HasPrefix(base, "authz") {
		return true
	}
	if dir == "pkg/hub/internal/authz" {
		return true
	}
	return false
}

func scanTreeForAuthzHubTypes(root string) ([]string, int, error) {
	var violations []string
	filesScanned := 0

	// pkgmove:scan-covers ./...
	// Recursive walk from the repository root matching every non-test
	// pkg/hub/authz*.go and pkg/hub/internal/authz/*.go file.
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			relDir, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			switch filepath.ToSlash(relDir) {
			case ".git", ".scion", "docs-site", "node_modules", "web/node_modules", "web/dist", "web/public":
				return filepath.SkipDir
			}
			switch d.Name() {
			case "testdata", "vendor", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		displayPath := filepath.ToSlash(rel)
		if !isAuthzProdFile(displayPath) {
			return nil
		}
		filesScanned++

		fset := token.NewFileSet()
		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", displayPath, parseErr)
		}

		ast.Inspect(file, func(n ast.Node) bool {
			ident, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			if forbiddenAuthzHubIdentityTypes[ident.Name] {
				pos := fset.Position(ident.Pos())
				violations = append(violations, fmt.Sprintf(
					"%s:%d: authz file names hub-owned identity type %q",
					displayPath, pos.Line, ident.Name,
				))
			}
			return true
		})
		return nil
	})
	return violations, filesScanned, err
}

func noHubTypesFindRepoRoot(t *testing.T) string {
	t.Helper()
	// scan-coverage:exempt finds the repository root by walking up to go.mod; reads no pkg/hub sources.
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate repository root (go.mod)")
		}
		dir = parent
	}
}
