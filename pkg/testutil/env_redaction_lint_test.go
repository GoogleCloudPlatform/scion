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

package testutil

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// nonCollectionEnvFields lists struct fields named "Env" whose type is a
// single non-secret string (such as a file path or deployment tier name)
// rather than an environment map or slice.
var nonCollectionEnvFields = map[string]bool{
	"Outputs.Env":      true, // harness manifest output file path (e.g. env.json)
	"v1.Env":           true, // server deployment environment name (e.g. "production")
	"roundTripped.Env": true, // round-tripped V1ServerConfig.Env deployment environment name
}

// TestNoRawEnvInTestFailureMessages guards against reintroducing test failure
// messages or testify assertions that dump whole environment slices/maps
// (os.Environ(), cmd.Env, *.Env, *.ResolvedEnv) into CI logs.
func TestNoRawEnvInTestFailureMessages(t *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot: %v", err)
	}

	var violations []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "web", "extras", "cr-ci":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rel, err)
		}
		violations = append(violations, scanRawEnvInTestFile(fset, file, filepath.ToSlash(rel))...)
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}

	if len(violations) > 0 {
		t.Errorf("found %d test assertion(s) that may print raw environment values (use pkg/testutil FormatEnvMap/FormatEnvSlice/DiffEnvMaps/AssertEnvMap*/AssertEnvSlice*):\n%s",
			len(violations), strings.Join(violations, "\n"))
	}
}

func TestEnvRedactionLintDetectsViolations(t *testing.T) {
	src := `package sample_test
import (
	"os"
	"os/exec"
	"testing"
	"github.com/stretchr/testify/assert"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
)
func TestSample(t *testing.T) {
	var cmd exec.Cmd
	var sc struct{ Opts struct{ Env map[string]string } }
	var req struct{ ResolvedEnv map[string]string }
	// Violations:
	t.Errorf("bad env: %v", sc.Opts.Env)
	t.Fatalf("bad cmd: %s", cmd.Env)
	t.Logf("bad environ: %q", os.Environ())
	assert.Equal(t, map[string]string{"A": "1"}, sc.Opts.Env)
	assert.NotContains(t, req.ResolvedEnv, "SECRET")
	// Clean:
	t.Errorf("good env: %s", testutil.FormatEnvMap(sc.Opts.Env))
	t.Errorf("single key: %q", sc.Opts.Env["A"])
	testutil.AssertEnvMapEqual(t, map[string]string{"A": "1"}, sc.Opts.Env)
	testutil.AssertEnvMapNotContainsKey(t, req.ResolvedEnv, "SECRET")
	assert.NotEmpty(t, sc.Opts.Env)
	assert.NotNil(t, sc.Opts.Env)
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample_test.go", src, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	got := scanRawEnvInTestFile(fset, file, "sample_test.go")
	if len(got) != 5 {
		t.Fatalf("expected 5 violations, got %d:\n%s", len(got), strings.Join(got, "\n"))
	}
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found above %s", dir)
		}
		dir = parent
	}
}

func scanRawEnvInTestFile(fset *token.FileSet, file *ast.File, relPath string) []string {
	var violations []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		fnName := sel.Sel.Name
		recvName := lintExprString(sel.X)

		isTestingLog := fnName == "Errorf" || fnName == "Fatalf" || fnName == "Logf" ||
			fnName == "Error" || fnName == "Fatal" || fnName == "Log"
		isTestify := recvName == "assert" || recvName == "require"
		if !isTestingLog && !isTestify {
			return true
		}
		if isTestify && (fnName == "NotNil" || fnName == "NotEmpty") {
			return true
		}

		startIdx := 0
		if fnName == "Errorf" || fnName == "Fatalf" || fnName == "Logf" {
			startIdx = 1
		}
		for i := startIdx; i < len(call.Args); i++ {
			if desc, bad := isRawEnvArg(call.Args[i]); bad {
				pos := fset.Position(call.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: %s.%s passes raw env %s", relPath, pos.Line, recvName, fnName, desc))
				break
			}
		}
		return true
	})
	return violations
}

func isRawEnvArg(expr ast.Expr) (string, bool) {
	switch x := expr.(type) {
	case *ast.CallExpr:
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "os" && sel.Sel.Name == "Environ" {
				return "os.Environ()", true
			}
		}
	case *ast.SelectorExpr:
		if x.Sel.Name == "Env" || x.Sel.Name == "ResolvedEnv" {
			full := lintExprString(x)
			for suffix := range nonCollectionEnvFields {
				if full == suffix || strings.HasSuffix(full, "."+suffix) {
					return "", false
				}
			}
			return full, true
		}
	}
	return "", false
}

func lintExprString(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return lintExprString(x.X) + "." + x.Sel.Name
	case *ast.CallExpr:
		return lintExprString(x.Fun) + "()"
	case *ast.IndexExpr:
		return lintExprString(x.X) + "[]"
	default:
		return ""
	}
}
