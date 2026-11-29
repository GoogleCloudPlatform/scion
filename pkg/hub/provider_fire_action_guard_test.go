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
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProviderActionFireCallSiteGuard enforces app-shaped-source-seams.md §2.1
// condition (v): ProviderAction.Fire may only be invoked from:
//  1. pkg/hub/provider_fire_action.go ((*providerFireAction).Fire — the
//     dispatcher's leased fire row), and
//  2. pkg/hub/action_github_comment.go ((*Server).postDispatchAgentAckComment —
//     the single named exception: the dispatcher's AfterRecord ack comment
//     hook after FinishTriggerFire).
//
// It also pins every production caller of GitHubSourceCommentAction() so no
// third entry point can obtain a ProviderAction and invoke Fire directly.
func TestProviderActionFireCallSiteGuard(t *testing.T) {
	allowedFireSites := map[string]map[string]bool{
		"provider_fire_action.go":  {"Fire": true},
		"action_github_comment.go": {"postDispatchAgentAckComment": true},
	}
	allowedAccessorSites := map[string]map[string]bool{
		"action_github_comment.go": {
			"newGitHubCommentFireAction":  true,
			"postDispatchAgentAckComment": true,
		},
	}

	foundFireSites := make(map[string]bool)
	foundAccessorSites := make(map[string]bool)

	fset := token.NewFileSet()
	// pkgmove:scan-covers pkg/hub/...
	// Walks every production Go file under pkg/hub and all subpackages to
	// enforce the §2.1 call-site invariant for ProviderAction.Fire and
	// GitHubSourceCommentAction.
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel := filepath.ToSlash(path)
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		// trigger/source declares ProviderAction; trigger/github implements CommentAction.
		if strings.HasPrefix(rel, "trigger/source/") || strings.HasPrefix(rel, "trigger/github/") {
			return nil
		}
		src, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		file, perr := parser.ParseFile(fset, rel, src, 0)
		if perr != nil {
			return perr
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			fnName := fn.Name.Name
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if sel.Sel.Name == "GitHubSourceCommentAction" {
					foundAccessorSites[rel+":"+fnName] = true
					if !allowedAccessorSites[rel][fnName] {
						pos := fset.Position(call.Pos())
						t.Errorf("%s:%d: disallowed caller %s of GitHubSourceCommentAction()", pos.Filename, pos.Line, fnName)
					}
					return true
				}
				if sel.Sel.Name != "Fire" {
					return true
				}
				isProviderActionFire := false
				if innerCall, ok := sel.X.(*ast.CallExpr); ok {
					if innerSel, ok := innerCall.Fun.(*ast.SelectorExpr); ok && innerSel.Sel.Name == "GitHubSourceCommentAction" {
						isProviderActionFire = true
					}
				}
				for _, arg := range call.Args {
					if comp, ok := arg.(*ast.CompositeLit); ok {
						if tSel, ok := comp.Type.(*ast.SelectorExpr); ok && tSel.Sel.Name == "ActionFireRequest" {
							isProviderActionFire = true
						}
					}
				}
				if isProviderActionFire {
					foundFireSites[rel+":"+fnName] = true
					if !allowedFireSites[rel][fnName] {
						pos := fset.Position(call.Pos())
						t.Errorf("%s:%d: disallowed ProviderAction.Fire call in %s (only providerFireAction.Fire and postDispatchAgentAckComment are permitted per §2.1)", pos.Filename, pos.Line, fnName)
					}
				}
				return true
			})
		}
		return nil
	})
	require.NoError(t, err)

	// Ensure both expected sites were actually observed so the guard cannot silently rot.
	assert.True(t, foundFireSites["provider_fire_action.go:Fire"], "expected ProviderAction.Fire call in provider_fire_action.go:Fire")
	assert.True(t, foundFireSites["action_github_comment.go:postDispatchAgentAckComment"], "expected ProviderAction.Fire call in action_github_comment.go:postDispatchAgentAckComment")
	assert.True(t, foundAccessorSites["action_github_comment.go:newGitHubCommentFireAction"], "expected GitHubSourceCommentAction call in newGitHubCommentFireAction")
	assert.True(t, foundAccessorSites["action_github_comment.go:postDispatchAgentAckComment"], "expected GitHubSourceCommentAction call in postDispatchAgentAckComment")
}
