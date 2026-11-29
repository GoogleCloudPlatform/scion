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
	"go/types"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

const (
	providerActionHubPkgPath    = "github.com/GoogleCloudPlatform/scion/pkg/hub"
	providerActionSourcePkgPath = "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

var allowedProviderActionFireSites = map[string]bool{
	providerActionHubPkgPath + ":action_provider_fire.go:(*providerFireAction).Fire":             true,
	providerActionHubPkgPath + ":action_github_comment.go:(*Server).postDispatchAgentAckComment": true,
}

func guardExprString(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return "*" + guardExprString(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return guardExprString(e.X) + "." + e.Sel.Name
	case *ast.IndexExpr:
		return guardExprString(e.X) + "[" + guardExprString(e.Index) + "]"
	default:
		return fmt.Sprintf("%T", expr)
	}
}

func guardFuncName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	return fmt.Sprintf("(%s).%s", guardExprString(fd.Recv.List[0].Type), fd.Name.Name)
}

func implementsProviderAction(t types.Type, iface *types.Interface) bool {
	if t == nil {
		return false
	}
	if types.Implements(t, iface) {
		return true
	}
	if _, isPtr := t.(*types.Pointer); !isPtr {
		if types.Implements(types.NewPointer(t), iface) {
			return true
		}
	}
	return false
}

// scanProviderActionFireSites type-checks the given non-test packages and
// returns every site ("<pkgPath>:<baseFile>:<funcName>") that references or
// invokes Fire on source.ProviderAction or any type implementing it.
func scanProviderActionFireSites(t *testing.T, overlay map[string][]byte, patterns ...string) map[string][]string {
	t.Helper()

	cfg := &packages.Config{
		Mode:       packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Dir:        ".",
		Tests:      false,
		BuildFlags: []string{"-tags=no_sqlite"},
		Overlay:    overlay,
	}
	// pkgmove:scan-covers pkg/hub/...
	// Type-checks all non-test packages under pkg/hub/... via go/packages.
	pkgs, err := packages.Load(cfg, patterns...)
	require.NoError(t, err, "packages.Load %v", patterns)
	require.Equal(t, 0, packages.PrintErrors(pkgs), "package load errors for %v", patterns)

	var providerActionIface *types.Interface
	for _, pkg := range pkgs {
		if pkg.PkgPath != providerActionSourcePkgPath {
			continue
		}
		obj := pkg.Types.Scope().Lookup("ProviderAction")
		require.NotNil(t, obj, "source.ProviderAction not found in %s", providerActionSourcePkgPath)
		iface, ok := obj.Type().Underlying().(*types.Interface)
		require.True(t, ok, "source.ProviderAction is not an interface")
		providerActionIface = iface
		break
	}
	require.NotNil(t, providerActionIface, "package %s was not loaded", providerActionSourcePkgPath)

	sites := make(map[string][]string)
	for _, pkg := range pkgs {
		if pkg.TypesInfo == nil {
			continue
		}
		for _, f := range pkg.Syntax {
			inspectNode := func(node ast.Node, enclosing string) {
				ast.Inspect(node, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "Fire" {
						return true
					}
					selection := pkg.TypesInfo.Selections[sel]
					if selection == nil {
						return true
					}
					if selection.Kind() != types.MethodVal && selection.Kind() != types.MethodExpr {
						return true
					}
					if !implementsProviderAction(selection.Recv(), providerActionIface) {
						return true
					}
					pos := pkg.Fset.Position(sel.Pos())
					key := fmt.Sprintf("%s:%s:%s", pkg.PkgPath, filepath.Base(pos.Filename), enclosing)
					sites[key] = append(sites[key], fmt.Sprintf("%s:%d", pos.Filename, pos.Line))
					return true
				})
			}
			for _, decl := range f.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					if d.Body != nil {
						inspectNode(d.Body, guardFuncName(d))
					}
				case *ast.GenDecl:
					inspectNode(d, "<package-init>")
				}
			}
		}
	}
	return sites
}

func disallowedProviderActionFireSites(sites map[string][]string) []string {
	var disallowed []string
	for site := range sites {
		if !allowedProviderActionFireSites[site] {
			disallowed = append(disallowed, site)
		}
	}
	sort.Strings(disallowed)
	return disallowed
}

// TestProviderActionFireCallSiteGuard enforces app-shaped-source-seams.md §2.1
// condition (v): ProviderAction.Fire (on source.ProviderAction or any concrete
// type implementing it) may only be invoked from:
//  1. pkg/hub/action_provider_fire.go ((*providerFireAction).Fire — the
//     dispatcher's leased fire row), and
//  2. pkg/hub/action_github_comment.go ((*Server).postDispatchAgentAckComment —
//     the single named exception: the dispatcher's AfterRecord ack comment
//     hook after FinishTriggerFire).
func TestProviderActionFireCallSiteGuard(t *testing.T) {
	sites := scanProviderActionFireSites(t, nil, "./...")

	for _, site := range disallowedProviderActionFireSites(sites) {
		t.Errorf("disallowed ProviderAction.Fire site %s (%v); only (*providerFireAction).Fire and (*Server).postDispatchAgentAckComment are permitted per §2.1", site, sites[site])
	}

	// Ensure both expected sites were actually observed so the guard cannot silently rot.
	for want := range allowedProviderActionFireSites {
		assert.NotEmpty(t, sites[want], "expected ProviderAction.Fire call at %s", want)
	}
}

// TestProviderActionFireCallSiteGuard_SelfTestMutants proves that the
// type-based guard catches all five mutant shapes (M1-M5), including variable
// requests, parameter-passed ProviderAction in pkg/hub/trigger, and concrete
// CommentAction calls inside pkg/hub/trigger/github.
func TestProviderActionFireCallSiteGuard_SelfTestMutants(t *testing.T) {
	hubDir, err := filepath.Abs(".")
	require.NoError(t, err)

	overlay := map[string][]byte{
		filepath.Join(hubDir, "zz_provider_fire_guard_mutants.go"): []byte(`package hub

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

func (s *Server) guardMutantM1(ctx context.Context) {
	_, _ = s.GitHubSourceCommentAction().Fire(ctx, source.ActionFireRequest{})
}

func (s *Server) guardMutantM2(ctx context.Context) {
	req := source.ActionFireRequest{}
	_, _ = s.newGitHubCommentFireAction().action.Fire(ctx, req)
}

func guardMutantM5(ctx context.Context, pa source.ProviderAction) {
	_, _ = pa.Fire(ctx, source.ActionFireRequest{})
}
`),
		filepath.Join(hubDir, "trigger", "zz_provider_fire_guard_mutants.go"): []byte(`package trigger

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

func guardMutantM3(ctx context.Context, pa source.ProviderAction, req source.ActionFireRequest) {
	_, _ = pa.Fire(ctx, req)
}
`),
		filepath.Join(hubDir, "trigger", "github", "zz_provider_fire_guard_mutants.go"): []byte(`package github

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

func guardMutantM4(ctx context.Context) {
	_, _ = (&CommentAction{}).Fire(ctx, source.ActionFireRequest{})
}
`),
	}

	sites := scanProviderActionFireSites(t, overlay, ".", "./trigger", "./trigger/github", "./trigger/source")
	disallowed := disallowedProviderActionFireSites(sites)

	wantMutants := []string{
		providerActionHubPkgPath + ":zz_provider_fire_guard_mutants.go:(*Server).guardMutantM1",
		providerActionHubPkgPath + ":zz_provider_fire_guard_mutants.go:(*Server).guardMutantM2",
		providerActionHubPkgPath + ":zz_provider_fire_guard_mutants.go:guardMutantM5",
		providerActionHubPkgPath + "/trigger:zz_provider_fire_guard_mutants.go:guardMutantM3",
		providerActionHubPkgPath + "/trigger/github:zz_provider_fire_guard_mutants.go:guardMutantM4",
	}
	for _, want := range wantMutants {
		assert.Contains(t, disallowed, want, "guard must catch mutant %s", want)
	}
}
