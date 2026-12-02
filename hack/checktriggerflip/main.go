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

// Command checktriggerflip enforces the structural authoring-flip invariant
// over pkg/hub/... (cli-shared-authoring-design.md §7.5, ptone/scion#10465):
// every CreateTrigger, UpdateTrigger, UpdateTriggerStatus, and DeleteTrigger
// call site in pkg/hub/... outside explicitly allow-listed internal
// maintenance/cascade/purge paths must pass through (*Server).agentAuthoringFlip.
//
// Exit codes: 0 no finding, 1 findings, 2 could not analyse.
package main

import (
	"fmt"
	"go/ast"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

const (
	hubPkgPath           = "github.com/GoogleCloudPlatform/scion/pkg/hub"
	storePkgPath         = "github.com/GoogleCloudPlatform/scion/pkg/store"
	hubStoreFakesPkgPath = "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	hubStoreFakesDAGRel  = "internal/hubstorefakes"
)

var guardedTriggerMutatorNames = []string{
	"CreateTrigger",
	"UpdateTrigger",
	"UpdateTriggerStatus",
	"DeleteTrigger",
}

// nonAuthoringTriggerWriteAllowed lists the ONLY non-agent-reachable internal
// maintenance, cascade, and fixture-purge functions permitted to write trigger
// rows without passing through (*Server).agentAuthoringFlip.
var nonAuthoringTriggerWriteAllowed = map[string]map[string]bool{
	"fixture_purge.go":                      {"(*Server).purgeFixtureTrigger": true},
	"schedule_creator_pause.go":             {"(*Server).pauseTriggerWithReason": true},
	"trigger_installation_role_backfill.go": {"(*Server).BackfillInstallationTriggerAgentRoles": true},
}

func verifyExcludedTestSupportInAreaDAG(dagPath string) error {
	raw, err := os.ReadFile(dagPath)
	if err != nil {
		return fmt.Errorf("read %s to verify %s testsupport declaration: %w", dagPath, hubStoreFakesDAGRel, err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "testsupport" && fields[1] == hubStoreFakesDAGRel {
			return nil
		}
	}
	return fmt.Errorf("%s is not declared as 'testsupport %s' in %s", hubStoreFakesPkgPath, hubStoreFakesDAGRel, dagPath)
}

type triggerFlipTargets struct {
	mutatorSigs map[string]*types.Signature
	gateFunc    *types.Func
}

func stripSignatureRecv(sig *types.Signature) *types.Signature {
	if sig.Recv() == nil {
		return sig
	}
	return types.NewSignatureType(nil, nil, nil, sig.Params(), sig.Results(), sig.Variadic())
}

func resolveTriggerFlipTargets(storePkg, hubPkg *types.Package) (triggerFlipTargets, error) {
	if storePkg == nil {
		return triggerFlipTargets{}, fmt.Errorf("missing store package")
	}
	tsObj := storePkg.Scope().Lookup("TriggerStore")
	if tsObj == nil {
		return triggerFlipTargets{}, fmt.Errorf("store.TriggerStore not found")
	}
	iface, ok := tsObj.Type().Underlying().(*types.Interface)
	if !ok {
		return triggerFlipTargets{}, fmt.Errorf("store.TriggerStore is not an interface")
	}
	wanted := make(map[string]bool, len(guardedTriggerMutatorNames))
	for _, name := range guardedTriggerMutatorNames {
		wanted[name] = true
	}
	sigs := make(map[string]*types.Signature, len(guardedTriggerMutatorNames))
	for i := 0; i < iface.NumMethods(); i++ {
		m := iface.Method(i)
		if !wanted[m.Name()] {
			continue
		}
		sig, ok := m.Type().(*types.Signature)
		if !ok {
			return triggerFlipTargets{}, fmt.Errorf("store.TriggerStore.%s is not a signature", m.Name())
		}
		sigs[m.Name()] = stripSignatureRecv(sig)
	}
	for _, name := range guardedTriggerMutatorNames {
		if sigs[name] == nil {
			return triggerFlipTargets{}, fmt.Errorf("store.TriggerStore.%s not found", name)
		}
	}

	var gateFunc *types.Func
	if hubPkg != nil {
		if srvObj := hubPkg.Scope().Lookup("Server"); srvObj != nil {
			mset := types.NewMethodSet(types.NewPointer(srvObj.Type()))
			if sel := mset.Lookup(hubPkg, "agentAuthoringFlip"); sel != nil {
				if fn, ok := sel.Obj().(*types.Func); ok {
					gateFunc = fn
				}
			}
		}
	}
	if gateFunc == nil {
		return triggerFlipTargets{}, fmt.Errorf("(*Server).agentAuthoringFlip not found in %s", hubPkgPath)
	}
	return triggerFlipTargets{
		mutatorSigs: sigs,
		gateFunc:    gateFunc,
	}, nil
}

func declKeyForFunc(fn *ast.FuncDecl) string {
	if fn == nil || fn.Name == nil {
		return ""
	}
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	recv := formatExpr(fn.Recv.List[0].Type)
	return fmt.Sprintf("(%s).%s", recv, fn.Name.Name)
}

func formatExpr(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return "*" + formatExpr(t.X)
	case *ast.SelectorExpr:
		return formatExpr(t.X) + "." + t.Sel.Name
	default:
		return fmt.Sprintf("%T", e)
	}
}

func isAllowedNonAuthoring(allow map[string]map[string]bool, relPath, declKey string) bool {
	if m, ok := allow[relPath]; ok {
		return m[declKey]
	}
	return false
}

func funcCallsGate(fn *ast.FuncDecl, info *types.Info, gateFunc *types.Func) bool {
	if fn == nil || fn.Body == nil || gateFunc == nil {
		return false
	}
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			if obj := info.Uses[sel.Sel]; obj == gateFunc {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func matchMutatorCall(call *ast.CallExpr, info *types.Info, targets triggerFlipTargets) (string, bool) {
	// Check selector method name + signature against store.TriggerStore mutators.
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
		name := sel.Sel.Name
		if wantSig, ok := targets.mutatorSigs[name]; ok {
			if tv, ok := info.Types[call.Fun]; ok && tv.Type != nil {
				if sig, ok := tv.Type.(*types.Signature); ok {
					if types.Identical(stripSignatureRecv(sig), wantSig) {
						return name, true
					}
				}
			}
		}
	}
	return "", false
}

func analyzePackages(pkgs []*packages.Package, repoRoot string, targets triggerFlipTargets, allow map[string]map[string]bool, checkStale bool) []string {
	var findings []string
	seenAllow := make(map[string]map[string]bool)

	for _, p := range pkgs {
		if p.PkgPath == hubStoreFakesPkgPath {
			continue
		}
		for _, f := range p.Syntax {
			pos := p.Fset.Position(f.Pos())
			relPath := filepath.ToSlash(pos.Filename)
			if repoRoot != "" {
				if r, err := filepath.Rel(filepath.Join(repoRoot, "pkg", "hub"), pos.Filename); err == nil && !strings.HasPrefix(r, "..") {
					relPath = filepath.ToSlash(r)
				}
			}
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				dkey := declKeyForFunc(fn)
				hasGate := funcCallsGate(fn, p.TypesInfo, targets.gateFunc)
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					mutName, matched := matchMutatorCall(call, p.TypesInfo, targets)
					if !matched {
						return true
					}
					if isAllowedNonAuthoring(allow, relPath, dkey) {
						if seenAllow[relPath] == nil {
							seenAllow[relPath] = make(map[string]bool)
						}
						seenAllow[relPath][dkey] = true
						return true
					}
					if !hasGate {
						cpos := p.Fset.Position(call.Pos())
						findings = append(findings, fmt.Sprintf("%s:%d: %s calls %s without passing through (*Server).agentAuthoringFlip",
							relPath, cpos.Line, dkey, mutName))
					}
					return true
				})
			}
		}
	}

	if checkStale {
		for rel, decls := range allow {
			for dk := range decls {
				if !seenAllow[rel][dk] {
					findings = append(findings, fmt.Sprintf("stale allow-list entry in checktriggerflip: %s %s", rel, dk))
				}
			}
		}
	}

	sort.Strings(findings)
	return findings
}

func loadAndCheck(dir string, pattern string, allow map[string]map[string]bool, checkStale bool) ([]string, error) {
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps,
		Dir: dir,
	}
	pkgs, err := packages.Load(cfg, pattern)
	if err != nil {
		return nil, fmt.Errorf("packages.Load(%s): %w", pattern, err)
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("no packages loaded for %s", pattern)
	}
	var loadErrs []string
	var storePkg, hubPkg *types.Package
	var selected []*packages.Package
	for _, p := range pkgs {
		for _, e := range p.Errors {
			loadErrs = append(loadErrs, e.Error())
		}
		if p.PkgPath == hubPkgPath {
			hubPkg = p.Types
		}
		importsStore := p.PkgPath == hubPkgPath
		packages.Visit([]*packages.Package{p}, func(dep *packages.Package) bool {
			if dep.PkgPath == storePkgPath {
				storePkg = dep.Types
				importsStore = true
			}
			if dep.PkgPath == hubPkgPath && hubPkg == nil {
				hubPkg = dep.Types
			}
			return true
		}, nil)
		if importsStore {
			selected = append(selected, p)
		}
	}
	if len(loadErrs) > 0 {
		return nil, fmt.Errorf("type-check errors:\n%s", strings.Join(loadErrs, "\n"))
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("no packages selected under %s", pattern)
	}
	targets, err := resolveTriggerFlipTargets(storePkg, hubPkg)
	if err != nil {
		return nil, err
	}
	return analyzePackages(selected, dir, targets, allow, checkStale), nil
}

func runSelfTest(repoRoot string, out io.Writer) int {
	// Self-test loads a synthetic overlay package inside a temporary directory
	// referencing the real pkg/store and a minimal Server.agentAuthoringFlip
	// stub to prove negative controls (CreateTrigger, UpdateTrigger,
	// UpdateTriggerStatus, DeleteTrigger without gate) are caught and a gated
	// caller passes.
	tmpDir, err := os.MkdirTemp("", "checktriggerflip-selftest-*")
	if err != nil {
		_, _ = fmt.Fprintf(out, "self-test tempdir: %v\n", err)
		return 2
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	goMod := fmt.Sprintf("module selftest\n\ngo 1.24\n\nrequire github.com/GoogleCloudPlatform/scion v0.0.0\n\nreplace github.com/GoogleCloudPlatform/scion => %s\n", repoRoot)
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte(goMod), 0o600); err != nil {
		_, _ = fmt.Fprintf(out, "self-test write go.mod: %v\n", err)
		return 2
	}
	src := `package selftest

import (
	"context"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type Server struct{}
func (s *Server) agentAuthoringFlip() {}

func (s *Server) goodCreate(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	s.agentAuthoringFlip()
	return tx.CreateTrigger(ctx, tr)
}

func (s *Server) badCreate(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	return tx.CreateTrigger(ctx, tr)
}

func (s *Server) badUpdate(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	return tx.UpdateTrigger(ctx, tr, store.TriggerFieldMask{}, 1, true, nil)
}

func (s *Server) badStatus(ctx context.Context, tx store.Store) error {
	return tx.UpdateTriggerStatus(ctx, "t1", store.TriggerStatusPaused, "")
}

func (s *Server) badDelete(ctx context.Context, tx store.Store) error {
	return tx.DeleteTrigger(ctx, "t1")
}
`
	if err := os.WriteFile(filepath.Join(tmpDir, "selftest.go"), []byte(src), 0o600); err != nil {
		_, _ = fmt.Fprintf(out, "self-test write selftest.go: %v\n", err)
		return 2
	}

	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps,
		Dir: tmpDir,
		Env: append(os.Environ(), "GOFLAGS=-mod=mod"),
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		_, _ = fmt.Fprintf(out, "self-test load: %v\n", err)
		return 2
	}
	var storePkg *types.Package
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			_, _ = fmt.Fprintf(out, "self-test errors: %v\n", p.Errors)
			return 2
		}
		packages.Visit([]*packages.Package{p}, func(dep *packages.Package) bool {
			if dep.PkgPath == storePkgPath {
				storePkg = dep.Types
			}
			return true
		}, nil)
	}
	// Resolve gateFunc from the selftest Server type.
	srvObj := pkgs[0].Types.Scope().Lookup("Server")
	mset := types.NewMethodSet(types.NewPointer(srvObj.Type()))
	gateFunc := mset.Lookup(pkgs[0].Types, "agentAuthoringFlip").Obj().(*types.Func)

	tsObj := storePkg.Scope().Lookup("TriggerStore")
	iface := tsObj.Type().Underlying().(*types.Interface)
	sigs := make(map[string]*types.Signature)
	for i := 0; i < iface.NumMethods(); i++ {
		m := iface.Method(i)
		for _, n := range guardedTriggerMutatorNames {
			if m.Name() == n {
				sigs[n] = stripSignatureRecv(m.Type().(*types.Signature))
			}
		}
	}
	targets := triggerFlipTargets{mutatorSigs: sigs, gateFunc: gateFunc}
	findings := analyzePackages(pkgs, "", targets, nil, false)

	expectedSubstrs := []string{
		"(*Server).badCreate calls CreateTrigger",
		"(*Server).badUpdate calls UpdateTrigger",
		"(*Server).badStatus calls UpdateTriggerStatus",
		"(*Server).badDelete calls DeleteTrigger",
	}
	if len(findings) != len(expectedSubstrs) {
		_, _ = fmt.Fprintf(out, "self-test FAIL: expected %d findings, got %d:\n%s\n", len(expectedSubstrs), len(findings), strings.Join(findings, "\n"))
		return 1
	}
	joined := strings.Join(findings, "\n")
	for _, want := range expectedSubstrs {
		if !strings.Contains(joined, want) {
			_, _ = fmt.Fprintf(out, "self-test FAIL: missing expected finding %q in:\n%s\n", want, joined)
			return 1
		}
	}
	if strings.Contains(joined, "goodCreate") {
		_, _ = fmt.Fprintf(out, "self-test FAIL: unexpected finding for goodCreate:\n%s\n", joined)
		return 1
	}
	_, _ = fmt.Fprintln(out, "check-trigger-flip self-test: PASS (4/4 negative controls caught, positive control clean)")
	return 0
}

func main() {
	repoRoot, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "getwd: %v\n", err)
		os.Exit(2)
	}
	for _, arg := range os.Args[1:] {
		if arg == "--self-test" {
			os.Exit(runSelfTest(repoRoot, os.Stdout))
		}
	}

	if err := verifyExcludedTestSupportInAreaDAG(filepath.Join(repoRoot, "hack", "areadag", "dag.txt")); err != nil {
		fmt.Fprintf(os.Stderr, "ABORT: %v\n", err)
		os.Exit(2)
	}

	findings, err := loadAndCheck(repoRoot, "./pkg/hub/...", nonAuthoringTriggerWriteAllowed, true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ABORT: %v\n", err)
		os.Exit(2)
	}
	if len(findings) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: %d trigger-authoring-flip finding(s):\n", len(findings))
		for _, f := range findings {
			fmt.Fprintf(os.Stderr, "  %s\n", f)
		}
		os.Exit(1)
	}
	fmt.Println("check-trigger-flip: PASS (all pkg/hub trigger write sites pass through (*Server).agentAuthoringFlip or are allow-listed non-authoring paths)")
}
