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
	"bufio"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

const (
	providerActionHubPkgPath    = "github.com/GoogleCloudPlatform/scion/pkg/hub"
	providerActionSourcePkgPath = "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	providerActionGitHubPkgPath = "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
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

// signatureTakesActionFireRequest reports whether sig has any parameter whose
// type is identical to source.ActionFireRequest (or *source.ActionFireRequest).
// Classifying by method signature rather than receiver interface catches
// concrete types, source.ProviderAction, narrow Fire-only interfaces, and
// generic type parameters alike.
func signatureTakesActionFireRequest(sig *types.Signature, actionFireReqType types.Type) bool {
	if sig == nil || actionFireReqType == nil {
		return false
	}
	params := sig.Params()
	for i := 0; i < params.Len(); i++ {
		pt := params.At(i).Type()
		if types.Identical(pt, actionFireReqType) {
			return true
		}
		if ptr, ok := pt.(*types.Pointer); ok && types.Identical(ptr.Elem(), actionFireReqType) {
			return true
		}
	}
	return false
}

// scanProviderActionFireSites type-checks the given non-test packages under
// default build tags and returns every site ("<pkgPath>:<baseFile>:<funcName>")
// that references or invokes a method named Fire whose signature accepts
// source.ActionFireRequest, regardless of receiver type.
//
// Because assertNoPositiveNoSQLiteTagInHub verifies that no non-test Go file
// under pkg/hub/... carries a positive `no_sqlite` build tag, a single
// default-tags scan covers every production file under pkg/hub/... (including
// `!no_sqlite` files).
func scanProviderActionFireSites(t *testing.T, overlay map[string][]byte, patterns ...string) map[string][]string {
	t.Helper()
	prevGOGC := debug.SetGCPercent(25)
	defer func() {
		debug.SetGCPercent(prevGOGC)
		runtime.GC()
		debug.FreeOSMemory()
	}()

	// When scanning all of ./..., split the large root pkg/hub package from the
	// subpackages so their AST and go/types graphs are never resident in memory
	// at the same time (keeping peak RSS well under SCION_HUB_TEST_MEM_CAP_BYTES).
	if len(overlay) == 0 && len(patterns) == 1 && patterns[0] == "./..." {
		// pkgmove:scan-covers pkg/hub/...
		// Type-checks all non-test packages under pkg/hub/... via go/packages.
		listCfg := &packages.Config{
			Mode:  packages.NeedName,
			Dir:   ".",
			Tests: false,
		}
		listed, err := packages.Load(listCfg, "./...")
		require.NoError(t, err, "packages.Load (list) ./...")
		require.Equal(t, 0, packages.PrintErrors(listed), "package list errors for ./...")
		var subPkgs []string
		for _, p := range listed {
			if p.PkgPath == providerActionHubPkgPath || p.PkgPath == providerActionSourcePkgPath {
				continue
			}
			subPkgs = append(subPkgs, p.PkgPath)
		}
		listed = nil

		merged := scanProviderActionFireSitesBatch(t, nil, ".", "./trigger/source")
		if len(subPkgs) > 0 {
			subBatch := append([]string{providerActionSourcePkgPath}, subPkgs...)
			for k, v := range scanProviderActionFireSitesBatch(t, nil, subBatch...) {
				merged[k] = append(merged[k], v...)
			}
		}
		return merged
	}

	return scanProviderActionFireSitesBatch(t, overlay, patterns...)
}

func scanProviderActionFireSitesBatch(t *testing.T, overlay map[string][]byte, patterns ...string) map[string][]string {
	t.Helper()
	defer func() {
		runtime.GC()
		debug.FreeOSMemory()
	}()

	cfg := &packages.Config{
		Mode:    packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Dir:     ".",
		Env:     guardPackagesEnv(),
		Tests:   false,
		Overlay: overlay,
	}
	// pkgmove:scan-covers pkg/hub/...
	// Type-checks all non-test packages under pkg/hub/... via go/packages.
	pkgs, err := packages.Load(cfg, patterns...)
	require.NoError(t, err, "packages.Load %v", patterns)
	require.Equal(t, 0, packages.PrintErrors(pkgs), "package load errors for %v", patterns)

	var actionFireReqType types.Type
	for _, pkg := range pkgs {
		if pkg.PkgPath != providerActionSourcePkgPath {
			continue
		}
		obj := pkg.Types.Scope().Lookup("ActionFireRequest")
		require.NotNil(t, obj, "source.ActionFireRequest not found in %s", providerActionSourcePkgPath)
		actionFireReqType = obj.Type()
		break
	}
	require.NotNil(t, actionFireReqType, "package %s was not loaded", providerActionSourcePkgPath)

	sites := make(map[string][]string)
	for i, pkg := range pkgs {
		if pkg.TypesInfo == nil {
			pkgs[i] = nil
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
					fn, ok := selection.Obj().(*types.Func)
					if !ok {
						return true
					}
					sig, ok := fn.Type().(*types.Signature)
					if !ok || !signatureTakesActionFireRequest(sig, actionFireReqType) {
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
		// Release per-package AST and type graphs immediately after scanning so
		// the deferred GC + FreeOSMemory returns the ~1.4 GiB packages.Load heap
		// to the OS before subsequent shard tests run.
		pkg.Syntax = nil
		pkg.TypesInfo = nil
		pkg.Types = nil
		pkg.Fset = nil
		pkgs[i] = nil
	}
	pkgs = nil
	actionFireReqType = nil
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

// exprRequiresPositiveNoSQLite reports whether a Go build constraint matches
// when `no_sqlite` is set while NOT matching under default tags (i.e. a file
// compiled only under `-tags=no_sqlite`).
func exprRequiresPositiveNoSQLite(expr constraint.Expr) bool {
	withNoSQLite := expr.Eval(func(tag string) bool { return tag == "no_sqlite" })
	withoutNoSQLite := expr.Eval(func(tag string) bool { return false })
	return withNoSQLite && !withoutNoSQLite
}

// assertNoPositiveNoSQLiteTagInHub verifies that no non-test Go file under
// pkg/hub/... carries a positive `no_sqlite` build tag, proving that a single
// default-tags packages.Load scan covers every production file in pkg/hub/...
func assertNoPositiveNoSQLiteTagInHub(t *testing.T) {
	t.Helper()
	var positive []string
	// pkgmove:scan-covers pkg/hub/...
	// Recursively checks build tags on every non-test Go file under pkg/hub/....
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if name == "testdata" || strings.HasPrefix(name, ".") && name != "." {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if strings.HasPrefix(line, "package ") {
				break
			}
			if constraint.IsGoBuild(line) || constraint.IsPlusBuild(line) {
				expr, parseErr := constraint.Parse(line)
				if parseErr == nil && exprRequiresPositiveNoSQLite(expr) {
					positive = append(positive, path+": "+line)
				}
			}
		}
		return scanner.Err()
	})
	require.NoError(t, err)
	assert.Empty(t, positive, "non-test files under pkg/hub/... with positive no_sqlite tag would be missed by default-tags scan")
}

// scanOutsideHubForActionFireRequest walks all non-test Go files in repoRoot
// outside pkg/hub/ and returns any file that imports pkg/hub/trigger/source or
// pkg/hub/trigger/github, or references ActionFireRequest.
func scanOutsideHubForActionFireRequest(t *testing.T, repoRoot string) []string {
	t.Helper()
	fset := token.NewFileSet()
	var violations []string

	// scan-coverage:exempt scans non-test Go files outside pkg/hub for source.ActionFireRequest
	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(repoRoot, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "pkg/hub" || rel == "web" || rel == "docs-site" {
				return filepath.SkipDir
			}
			base := d.Name()
			if rel != "." && (strings.HasPrefix(base, ".") || base == "vendor" || base == "node_modules" || base == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		parsed, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", rel, parseErr)
		}
		for _, imp := range parsed.Imports {
			impPath, unqErr := strconv.Unquote(imp.Path.Value)
			if unqErr != nil {
				continue
			}
			if impPath == providerActionSourcePkgPath || impPath == providerActionGitHubPkgPath {
				violations = append(violations, fmt.Sprintf("%s imports %s", rel, impPath))
			}
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == "ActionFireRequest" {
				pos := fset.Position(id.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d references ActionFireRequest", rel, pos.Line))
			}
			return true
		})
		return nil
	})
	require.NoError(t, err)
	sort.Strings(violations)
	return violations
}

// TestProviderActionFireCallSiteGuard enforces app-shaped-source-seams.md §2.1
// condition (v): any Fire method accepting source.ActionFireRequest may only
// be invoked from:
//  1. pkg/hub/action_provider_fire.go ((*providerFireAction).Fire — the
//     dispatcher's leased fire row), and
//  2. pkg/hub/action_github_comment.go ((*Server).postDispatchAgentAckComment —
//     the single named exception: the dispatcher's AfterRecord ack comment
//     hook after FinishTriggerFire).
//
// It also ensures no non-test file under pkg/hub/... is hidden behind a
// positive no_sqlite tag, and no non-test file outside pkg/hub/... imports
// pkg/hub/trigger/source or references source.ActionFireRequest.
func TestProviderActionFireCallSiteGuard(t *testing.T) {
	assertNoPositiveNoSQLiteTagInHub(t)

	sites := scanProviderActionFireSites(t, nil, "./...")

	for _, site := range disallowedProviderActionFireSites(sites) {
		t.Errorf("disallowed ProviderAction.Fire site %s (%v); only (*providerFireAction).Fire and (*Server).postDispatchAgentAckComment are permitted per §2.1", site, sites[site])
	}

	// Ensure both expected sites were actually observed so the guard cannot silently rot.
	for want := range allowedProviderActionFireSites {
		assert.NotEmpty(t, sites[want], "expected ProviderAction.Fire call at %s", want)
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	outside := scanOutsideHubForActionFireRequest(t, repoRoot)
	assert.Empty(t, outside, "non-test packages outside pkg/hub/... must not reference source.ActionFireRequest or import trigger/source or trigger/github")
}

// TestProviderActionFireCallSiteGuard_SelfTestMutants proves that the guard
// catches every mutant shape:
//   - M1: direct GitHubSourceCommentAction().Fire(...) in pkg/hub
//   - M2: variable request with .action.Fire(ctx, req) in pkg/hub
//   - M3: parameter-passed ProviderAction in pkg/hub/trigger
//   - M4: concrete (&CommentAction{}).Fire(...) in pkg/hub/trigger/github
//   - M5: parameter-passed ProviderAction in pkg/hub
//   - M6: narrow Fire-only interface holding GitHubSourceCommentAction() in pkg/hub
//   - M7: generic type parameter constrained only on Fire in pkg/hub
//   - M9: narrow Fire-only interface in pkg/hub/trigger
//   - Outside pkg/hub: non-test file under cmd/ referencing source.ActionFireRequest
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

type guardNarrowFirer interface {
	Fire(ctx context.Context, req source.ActionFireRequest) (source.ActionFireResult, error)
}

func (s *Server) guardMutantM6(ctx context.Context) {
	var f guardNarrowFirer = s.GitHubSourceCommentAction()
	_, _ = f.Fire(ctx, source.ActionFireRequest{})
}

func guardMutantM7[T interface {
	Fire(context.Context, source.ActionFireRequest) (source.ActionFireResult, error)
}](ctx context.Context, target T) {
	_, _ = target.Fire(ctx, source.ActionFireRequest{})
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

type triggerNarrowFirer interface {
	Fire(context.Context, source.ActionFireRequest) (source.ActionFireResult, error)
}

func guardMutantM9(ctx context.Context, f triggerNarrowFirer, req source.ActionFireRequest) {
	_, _ = f.Fire(ctx, req)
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
		providerActionHubPkgPath + ":zz_provider_fire_guard_mutants.go:(*Server).guardMutantM6",
		providerActionHubPkgPath + ":zz_provider_fire_guard_mutants.go:guardMutantM7",
		providerActionHubPkgPath + "/trigger:zz_provider_fire_guard_mutants.go:guardMutantM3",
		providerActionHubPkgPath + "/trigger:zz_provider_fire_guard_mutants.go:guardMutantM9",
		providerActionHubPkgPath + "/trigger/github:zz_provider_fire_guard_mutants.go:guardMutantM4",
	}
	for _, want := range wantMutants {
		assert.Contains(t, disallowed, want, "guard must catch mutant %s", want)
	}

	// Self-test outside-pkg/hub scope guard: non-test files under cmd/ and
	// nested pkg/x/web/ calling Fire with source.ActionFireRequest must both
	// be flagged (only repo-root web/ and docs-site/ are skipped).
	tmpRepo := t.TempDir()
	outsideFile := filepath.Join(tmpRepo, "cmd", "scion", "zz_outside_fire_mutant.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(outsideFile), 0o755))
	require.NoError(t, os.WriteFile(outsideFile, []byte(`package main

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

func outsideMutant(ctx context.Context, pa source.ProviderAction) {
	_, _ = pa.Fire(ctx, source.ActionFireRequest{})
}
`), 0o600))
	nestedWebFile := filepath.Join(tmpRepo, "pkg", "x", "web", "zz_nested_web_mutant.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(nestedWebFile), 0o755))
	require.NoError(t, os.WriteFile(nestedWebFile, []byte(`package web

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

func nestedWebMutant(ctx context.Context, pa source.ProviderAction) {
	_, _ = pa.Fire(ctx, source.ActionFireRequest{})
}
`), 0o600))
	outsideViolations := scanOutsideHubForActionFireRequest(t, tmpRepo)
	assert.NotEmpty(t, outsideViolations, "outside-pkg/hub guard must catch call referencing source.ActionFireRequest")
	assert.Contains(t, outsideViolations, "cmd/scion/zz_outside_fire_mutant.go imports "+providerActionSourcePkgPath)
	assert.Contains(t, outsideViolations, "pkg/x/web/zz_nested_web_mutant.go imports "+providerActionSourcePkgPath)
}
