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
// over pkg/hub/... (cli-shared-authoring-design.md §7.5, ptone/scion#10465,
// ptone/scion#10675):
// every CreateTrigger, UpdateTrigger, UpdateTriggerStatus, DeleteTrigger,
// DeleteTriggersByProject, DeleteWebhookEndpoint, and
// DeleteWebhookEndpointForBoundAgent reference in pkg/hub/... outside
// explicitly allow-listed system cascade / purge / backfill paths must be a
// direct call control-flow dominated (over a per-function CFG) by an
// `if s.agentAuthoringFlip(...) == agentAuthoringFlipHandled { return ... }`
// (or non-returning panic/os.Exit/log.Fatal*) guard. Mutator references as
// method values, method expressions, or aliases outside call position are
// rejected unless the enclosing function is allow-listed. Furthermore, every
// allow-listed function must take NO principal-bearing or HTTP request
// parameter (system-actor invariant).
//
// Exit codes: 0 no finding, 1 findings, 2 could not analyse.
package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/cfg"
	"golang.org/x/tools/go/packages"
)

const (
	hubPkgPath             = "github.com/GoogleCloudPlatform/scion/pkg/hub"
	triggerHandlersPkgPath = "github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	storePkgPath           = "github.com/GoogleCloudPlatform/scion/pkg/store"
	hubStoreFakesPkgPath   = "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	hubStoreFakesDAGRel    = "internal/hubstorefakes"
)

var guardedTriggerMutatorNames = []string{
	"CreateTrigger",
	"UpdateTrigger",
	"UpdateTriggerStatus",
	"DeleteTrigger",
	"DeleteTriggersByProject",
	"DeleteWebhookEndpoint",
	"DeleteWebhookEndpointForBoundAgent",
}

// nonAuthoringTriggerWriteAllowed lists the ONLY system cascade, purge, and
// backfill functions permitted to call trigger-mutating store methods without
// passing through (*Server).agentAuthoringFlip. Every allow-listed function
// must take NO principal-bearing or HTTP request parameter.
var nonAuthoringTriggerWriteAllowed = map[string]map[string]bool{
	// Fixture purge (fixture principals only; never authored content).
	"fixture_purge.go": {
		"(*Server).purgeFixtureTrigger":         true,
		"(*Server).purgeFixtureWebhookEndpoint": true,
	},
	// System cascade on source/target/principal deletion; fixed pause with system reason.
	"triggerhandlers/trigger_creator_pause.go": {
		"(Service).PauseTriggerWithReason": true,
	},
	// System cascade on PR reopen; fixed resume of pr_closed triggers with revision CAS.
	"triggerhandlers/trigger_pr_close_pause.go": {
		"(Service).resumePRClosedTrigger": true,
	},
	// Boot/startup installation-role backfill command only.
	"trigger_installation_role_backfill.go": {
		"(*Server).BackfillInstallationTriggerAgentRoles": true,
	},
	// System cascade on authorized project deletion; removes all project triggers.
	"project_deletion_service.go": {
		"(*ProjectDeletionService).cascadeSecurityState": true,
	},
	// System cascade on bound agent deletion; fixed delete/pause with system reason.
	"webhook_endpoint_cascade.go": {
		"(*Server).deleteAgentLifetimeWebhookEndpoint": true,
	},
	// System cascade on authorized webhook endpoint deletion; fixed pause with source_deleted.
	"handlers_webhook_endpoints.go": {
		"(*Server).deleteWebhookEndpointCascadeInTx": true,
	},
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

type gateKind int

const (
	gateKindMethod gateKind = iota
	gateKindIfaceMethod
)

type triggerFlipGateSpec struct {
	pkgPath   string
	typeName  string
	method    string
	kind      gateKind
	constPkg  string
	constName string
	required  bool
}

type resolvedGatePair struct {
	gateFunc     *types.Func
	handledConst *types.Const
}

func defaultTriggerFlipGateSpecs() []triggerFlipGateSpec {
	return []triggerFlipGateSpec{
		{
			pkgPath:   hubPkgPath,
			typeName:  "Server",
			method:    "agentAuthoringFlip",
			kind:      gateKindMethod,
			constPkg:  hubPkgPath,
			constName: "agentAuthoringFlipHandled",
			required:  true,
		},
		{
			pkgPath:   triggerHandlersPkgPath,
			typeName:  "Deps",
			method:    "AgentAuthoringFlip",
			kind:      gateKindIfaceMethod,
			constPkg:  triggerHandlersPkgPath,
			constName: "AgentAuthoringFlipHandled",
			required:  true,
		},
	}
}

type triggerFlipTargets struct {
	mutatorFuncs map[*types.Func]string
	mutatorSigs  map[string]*types.Signature
	gates        []resolvedGatePair
}

func resolveGateFunc(pkg *types.Package, spec triggerFlipGateSpec) *types.Func {
	if pkg == nil {
		return nil
	}
	typeObj := pkg.Scope().Lookup(spec.typeName)
	if typeObj == nil {
		return nil
	}
	switch spec.kind {
	case gateKindMethod:
		for _, recvType := range []types.Type{types.NewPointer(typeObj.Type()), typeObj.Type()} {
			mset := types.NewMethodSet(recvType)
			if sel := mset.Lookup(pkg, spec.method); sel != nil {
				if fn, ok := sel.Obj().(*types.Func); ok {
					return fn
				}
			}
		}
	case gateKindIfaceMethod:
		iface, ok := typeObj.Type().Underlying().(*types.Interface)
		if !ok {
			return nil
		}
		for i := 0; i < iface.NumMethods(); i++ {
			m := iface.Method(i)
			if m.Name() == spec.method {
				return m
			}
		}
	}
	return nil
}

func resolveGateConst(pkg *types.Package, constName string) *types.Const {
	if pkg == nil {
		return nil
	}
	if obj := pkg.Scope().Lookup(constName); obj != nil {
		if c, ok := obj.(*types.Const); ok {
			return c
		}
	}
	return nil
}

func stripSignatureRecv(sig *types.Signature) *types.Signature {
	if sig.Recv() == nil {
		return sig
	}
	return types.NewSignatureType(nil, nil, nil, sig.Params(), sig.Results(), sig.Variadic())
}

func resolveTriggerFlipTargets(storePkg *types.Package, pkgsByPath map[string]*types.Package, specs []triggerFlipGateSpec) (triggerFlipTargets, error) {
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
	funcs := make(map[*types.Func]string, len(guardedTriggerMutatorNames))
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
		funcs[m.Origin()] = m.Name()
	}
	for _, name := range guardedTriggerMutatorNames {
		if sigs[name] == nil {
			return triggerFlipTargets{}, fmt.Errorf("store.TriggerStore.%s not found", name)
		}
	}
	// Also record *types.Func objects for other interfaces/concrete types in storePkg
	// (e.g. store.Store or concrete implementations) whose methods match.
	recordMatchingMethods := func(mset *types.MethodSet) {
		for i := 0; i < mset.Len(); i++ {
			fn, ok := mset.At(i).Obj().(*types.Func)
			if !ok {
				continue
			}
			wantSig, ok := sigs[fn.Name()]
			if !ok {
				continue
			}
			if sig, ok := fn.Type().(*types.Signature); ok && types.Identical(stripSignatureRecv(sig), wantSig) {
				funcs[fn.Origin()] = fn.Name()
			}
		}
	}
	for _, name := range storePkg.Scope().Names() {
		tn, ok := storePkg.Scope().Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}
		t := tn.Type()
		recordMatchingMethods(types.NewMethodSet(t))
		recordMatchingMethods(types.NewMethodSet(types.NewPointer(t)))
	}

	var gates []resolvedGatePair
	for _, spec := range specs {
		gateFunc := resolveGateFunc(pkgsByPath[spec.pkgPath], spec)
		if gateFunc == nil {
			if spec.required {
				return triggerFlipTargets{}, fmt.Errorf("required gate %s.%s not found in %s", spec.typeName, spec.method, spec.pkgPath)
			}
			continue
		}
		handledConst := resolveGateConst(pkgsByPath[spec.constPkg], spec.constName)
		if handledConst == nil {
			if spec.required {
				return triggerFlipTargets{}, fmt.Errorf("required handled constant %s not found in %s", spec.constName, spec.constPkg)
			}
			continue
		}
		gates = append(gates, resolvedGatePair{
			gateFunc:     gateFunc,
			handledConst: handledConst,
		})
	}
	if len(gates) == 0 {
		return triggerFlipTargets{}, fmt.Errorf("no trigger authoring-flip gates resolved")
	}
	return triggerFlipTargets{
		mutatorFuncs: funcs,
		mutatorSigs:  sigs,
		gates:        gates,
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

func exprCallsGate(e ast.Expr, info *types.Info, gateFunc *types.Func) bool {
	call, ok := unwrapParens(e).(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := unwrapParens(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	return info.Uses[sel.Sel] == gateFunc
}

func exprIsHandledConst(e ast.Expr, info *types.Info, handledConst *types.Const) bool {
	switch n := unwrapParens(e).(type) {
	case *ast.Ident:
		return info.Uses[n] == handledConst
	case *ast.SelectorExpr:
		return info.Uses[n.Sel] == handledConst
	default:
		return false
	}
}

func condMatchesGate(cond ast.Expr, info *types.Info, targets triggerFlipTargets) bool {
	bin, ok := unwrapParens(cond).(*ast.BinaryExpr)
	if !ok || bin.Op != token.EQL {
		return false
	}
	for _, g := range targets.gates {
		if (exprCallsGate(bin.X, info, g.gateFunc) && exprIsHandledConst(bin.Y, info, g.handledConst)) ||
			(exprCallsGate(bin.Y, info, g.gateFunc) && exprIsHandledConst(bin.X, info, g.handledConst)) {
			return true
		}
	}
	return false
}

// callMayReturn returns false for calls known never to return (panic, os.Exit,
// log.Fatal*), matching D1 so `if gate == handled { panic(...) }` counts as
// unconditionally terminating.
func callMayReturn(call *ast.CallExpr, info *types.Info) bool {
	if call == nil || info == nil {
		return true
	}
	switch fun := unwrapParens(call.Fun).(type) {
	case *ast.Ident:
		if b, ok := info.Uses[fun].(*types.Builtin); ok && b.Name() == "panic" {
			return false
		}
	case *ast.SelectorExpr:
		if fn, ok := info.Uses[fun.Sel].(*types.Func); ok && fn.Pkg() != nil {
			switch fn.Pkg().Path() {
			case "os":
				if fn.Name() == "Exit" {
					return false
				}
			case "log":
				if strings.HasPrefix(fn.Name(), "Fatal") {
					return false
				}
			}
		}
	}
	return true
}

type gateBlockInfo struct {
	block     *cfg.Block
	trueReach map[int32]bool
}

type funcCFGAnalysis struct {
	graph      *cfg.CFG
	dom        [][]bool // dom[b][d] is true iff block d dominates block b
	gateBlocks []gateBlockInfo
	gateLines  []int // all gate `if` lines anywhere in fn.Body (including sibling paths and closures)
}

func computeDominators(g *cfg.CFG) [][]bool {
	n := len(g.Blocks)
	dom := make([][]bool, n)
	if n == 0 {
		return dom
	}
	preds := make([][]int32, n)
	for _, b := range g.Blocks {
		if !b.Live {
			continue
		}
		for _, s := range b.Succs {
			if s.Live {
				preds[s.Index] = append(preds[s.Index], b.Index)
			}
		}
	}
	for i, b := range g.Blocks {
		dom[i] = make([]bool, n)
		if !b.Live {
			continue
		}
		if i == 0 {
			dom[0][0] = true
			continue
		}
		for j, other := range g.Blocks {
			if other.Live {
				dom[i][j] = true
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for i := 1; i < n; i++ {
			if !g.Blocks[i].Live {
				continue
			}
			ps := preds[i]
			if len(ps) == 0 {
				continue
			}
			for j := 0; j < n; j++ {
				want := j == i
				if !want {
					want = true
					for _, p := range ps {
						if !dom[p][j] {
							want = false
							break
						}
					}
				}
				if dom[i][j] != want {
					dom[i][j] = want
					changed = true
				}
			}
		}
	}
	return dom
}

// gateTrueBranchTerminates verifies that every CFG path starting at gateBlock's
// true successor (Succs[0]) stays within ifStmt.Body, never reaches gateBlock or
// its false successor (Succs[1]), and terminates without falling through.
// Returns (true, trueReach) when valid, where trueReach is the set of blocks
// reachable from Succs[0].
func gateTrueBranchTerminates(gateBlock *cfg.Block, ifStmt *ast.IfStmt) (bool, map[int32]bool) {
	if len(gateBlock.Succs) != 2 || ifStmt == nil || ifStmt.Body == nil {
		return false, nil
	}
	trueSucc := gateBlock.Succs[0]
	falseSucc := gateBlock.Succs[1]
	bodyPos := ifStmt.Body.Pos()
	bodyEnd := ifStmt.Body.End()

	visited := make(map[int32]bool)
	queue := []*cfg.Block{trueSucc}
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		if visited[u.Index] {
			continue
		}
		if u == gateBlock || u == falseSucc {
			return false, nil
		}
		// Ensure u stays inside ifStmt.Body (rules out break/continue/goto out of the if).
		if len(u.Nodes) > 0 {
			for _, nd := range u.Nodes {
				if nd.Pos() < bodyPos || nd.End() > bodyEnd {
					return false, nil
				}
			}
		} else if u.Stmt != nil {
			if u.Stmt.Pos() < bodyPos || u.Stmt.End() > bodyEnd {
				return false, nil
			}
		}
		visited[u.Index] = true
		for _, s := range u.Succs {
			if !visited[s.Index] {
				queue = append(queue, s)
			}
		}
	}
	return true, visited
}

func buildFuncCFGAnalysis(fn *ast.FuncDecl, fset *token.FileSet, info *types.Info, targets triggerFlipTargets) *funcCFGAnalysis {
	g := cfg.New(fn.Body, func(call *ast.CallExpr) bool {
		return callMayReturn(call, info)
	})
	dom := computeDominators(g)

	var gateBlocks []gateBlockInfo
	for _, b := range g.Blocks {
		if !b.Live || len(b.Succs) != 2 || len(b.Nodes) == 0 {
			continue
		}
		if b.Succs[0].Kind != cfg.KindIfThen {
			continue
		}
		ifStmt, ok := b.Succs[0].Stmt.(*ast.IfStmt)
		if !ok || !condMatchesGate(ifStmt.Cond, info, targets) {
			continue
		}
		if ok, trueReach := gateTrueBranchTerminates(b, ifStmt); ok {
			gateBlocks = append(gateBlocks, gateBlockInfo{
				block:     b,
				trueReach: trueReach,
			})
		}
	}

	var gateLines []int
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		ifStmt, ok := n.(*ast.IfStmt)
		if !ok {
			return true
		}
		if condMatchesGate(ifStmt.Cond, info, targets) {
			gateLines = append(gateLines, fset.Position(ifStmt.Pos()).Line)
		}
		return true
	})
	sort.Ints(gateLines)

	return &funcCFGAnalysis{
		graph:      g,
		dom:        dom,
		gateBlocks: gateBlocks,
		gateLines:  gateLines,
	}
}

func (a *funcCFGAnalysis) blockForCall(call *ast.CallExpr) *cfg.Block {
	var best *cfg.Block
	var bestSpan token.Pos
	for _, b := range a.graph.Blocks {
		for _, nd := range b.Nodes {
			if nd.Pos() <= call.Pos() && call.End() <= nd.End() {
				span := nd.End() - nd.Pos()
				if best == nil || span < bestSpan {
					best = b
					bestSpan = span
				}
			}
		}
	}
	return best
}

// isCallDominated returns true iff some valid gate block strictly dominates the
// call's CFG block and the call is NOT reachable along the gate's true edge.
func (a *funcCFGAnalysis) isCallDominated(call *ast.CallExpr) bool {
	b := a.blockForCall(call)
	if b == nil || !b.Live {
		return false
	}
	for _, gb := range a.gateBlocks {
		if gb.block.Index == b.Index {
			continue // must strictly dominate
		}
		if a.dom[b.Index][gb.block.Index] && !gb.trueReach[b.Index] {
			return true
		}
	}
	return false
}

// nearestGateLine returns the closest gate `if` line in fn.Body to callLine
// (preferring the nearest gate at or before callLine), or (0, false) if none.
func (a *funcCFGAnalysis) nearestGateLine(callLine int) (int, bool) {
	if len(a.gateLines) == 0 {
		return 0, false
	}
	bestBefore := 0
	for _, gl := range a.gateLines {
		if gl <= callLine {
			bestBefore = gl
		}
	}
	if bestBefore > 0 {
		return bestBefore, true
	}
	return a.gateLines[0], true
}

// isPrincipalBearingParamType returns true if t is an HTTP request/response
// type or a principal/identity-bearing type (e.g. *http.Request,
// http.ResponseWriter, Identity, UserIdentity, AgentIdentity,
// *DelegatedAgentIdentity, *ScopedUserIdentity). Used to enforce the
// architect's pre-freeze system-actor invariant on every allow-listed function.
func isPrincipalBearingParamType(t types.Type) (string, bool) {
	if t == nil {
		return "", false
	}
	s := t.String()
	// Strip pointer if present for named type checks.
	base := t
	if ptr, ok := t.(*types.Pointer); ok {
		base = ptr.Elem()
	}
	if named, ok := base.(*types.Named); ok {
		obj := named.Obj()
		if obj != nil {
			pkgPath := ""
			if obj.Pkg() != nil {
				pkgPath = obj.Pkg().Path()
			}
			name := obj.Name()
			if pkgPath == "net/http" && (name == "Request" || name == "ResponseWriter") {
				return s, true
			}
			switch name {
			case "Identity", "UserIdentity", "AgentIdentity",
				"DelegatedAgentIdentity", "ScopedUserIdentity",
				"AuthenticatedUser", "AuthenticatedAgent":
				return s, true
			}
		}
	}
	return "", false
}

// checkAllowListedFuncSystemActor verifies that an allow-listed function takes
// no principal-bearing or HTTP-request parameter.
func checkAllowListedFuncSystemActor(fn *ast.FuncDecl, info *types.Info) []string {
	if fn == nil || fn.Type == nil || fn.Type.Params == nil {
		return nil
	}
	var bad []string
	for _, field := range fn.Type.Params.List {
		t := info.TypeOf(field.Type)
		if desc, isBad := isPrincipalBearingParamType(t); isBad {
			bad = append(bad, desc)
		}
	}
	return bad
}

func unwrapParens(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

func matchMutatorFunc(obj types.Object, targets triggerFlipTargets) (string, bool) {
	fn, ok := obj.(*types.Func)
	if !ok || fn == nil {
		return "", false
	}
	if name, ok := targets.mutatorFuncs[fn.Origin()]; ok {
		return name, true
	}
	if wantSig, ok := targets.mutatorSigs[fn.Name()]; ok {
		if sig, ok := fn.Type().(*types.Signature); ok {
			if types.Identical(stripSignatureRecv(sig), wantSig) {
				return fn.Name(), true
			}
		}
	}
	return "", false
}

func matchMutatorSelector(sel *ast.SelectorExpr, info *types.Info, targets triggerFlipTargets) (string, bool) {
	if sel == nil || info == nil {
		return "", false
	}
	if obj := info.Uses[sel.Sel]; obj != nil {
		if name, ok := matchMutatorFunc(obj, targets); ok {
			return name, true
		}
	}
	if selection, ok := info.Selections[sel]; ok && selection != nil {
		if name, ok := matchMutatorFunc(selection.Obj(), targets); ok {
			return name, true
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
				if gd, ok := decl.(*ast.GenDecl); ok {
					ast.Inspect(gd, func(n ast.Node) bool {
						sel, ok := n.(*ast.SelectorExpr)
						if !ok {
							return true
						}
						if mutName, matched := matchMutatorSelector(sel, p.TypesInfo, targets); matched {
							spos := p.Fset.Position(sel.Pos())
							findings = append(findings, fmt.Sprintf("%s:%d: package-level declaration references %s: referenced as a method value/alias (line %d)",
								relPath, spos.Line, mutName, spos.Line))
						}
						return true
					})
					continue
				}
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				dkey := declKeyForFunc(fn)
				allowed := isAllowedNonAuthoring(allow, relPath, dkey)
				if allowed {
					if badParams := checkAllowListedFuncSystemActor(fn, p.TypesInfo); len(badParams) > 0 {
						fpos := p.Fset.Position(fn.Pos())
						findings = append(findings, fmt.Sprintf("%s:%d: allow-listed %s takes principal-bearing/request parameter(s) %v (allow-listed functions must be system-actor paths)",
							relPath, fpos.Line, dkey, badParams))
					}
				}
				var cfgAnalysis *funcCFGAnalysis
				callFunToCall := make(map[ast.Expr]*ast.CallExpr)
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if call, ok := n.(*ast.CallExpr); ok {
						callFunToCall[unwrapParens(call.Fun)] = call
					}
					return true
				})
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					mutName, matched := matchMutatorSelector(sel, p.TypesInfo, targets)
					if !matched {
						return true
					}
					if allowed {
						if seenAllow[relPath] == nil {
							seenAllow[relPath] = make(map[string]bool)
						}
						seenAllow[relPath][dkey] = true
						return true
					}
					if call, isCall := callFunToCall[sel]; isCall {
						if cfgAnalysis == nil {
							cfgAnalysis = buildFuncCFGAnalysis(fn, p.Fset, p.TypesInfo, targets)
						}
						if !cfgAnalysis.isCallDominated(call) {
							cpos := p.Fset.Position(call.Pos())
							if gateLine, hasGate := cfgAnalysis.nearestGateLine(cpos.Line); hasGate {
								findings = append(findings, fmt.Sprintf("%s:%d: %s calls %s: not dominated (gate at line %d is on a sibling path)",
									relPath, cpos.Line, dkey, mutName, gateLine))
							} else {
								findings = append(findings, fmt.Sprintf("%s:%d: %s calls %s without a dominating `if s.agentAuthoringFlip(...) == agentAuthoringFlipHandled { return ... }` guard",
									relPath, cpos.Line, dkey, mutName))
							}
						}
						return true
					}
					spos := p.Fset.Position(sel.Pos())
					findings = append(findings, fmt.Sprintf("%s:%d: %s references %s: referenced as a method value/alias (line %d)",
						relPath, spos.Line, dkey, mutName, spos.Line))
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
	return loadAndCheckWithSpecs(dir, pattern, defaultTriggerFlipGateSpecs(), allow, checkStale)
}

func loadAndCheckWithSpecs(dir string, pattern string, specs []triggerFlipGateSpec, allow map[string]map[string]bool, checkStale bool) ([]string, error) {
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
	var storePkg *types.Package
	pkgsByPath := make(map[string]*types.Package)
	var selected []*packages.Package
	for _, p := range pkgs {
		for _, e := range p.Errors {
			loadErrs = append(loadErrs, e.Error())
		}
		if p.Types != nil {
			pkgsByPath[p.PkgPath] = p.Types
		}
		importsStore := p.PkgPath == hubPkgPath
		packages.Visit([]*packages.Package{p}, func(dep *packages.Package) bool {
			if dep.Types != nil {
				if _, exists := pkgsByPath[dep.PkgPath]; !exists {
					pkgsByPath[dep.PkgPath] = dep.Types
				}
			}
			if dep.PkgPath == storePkgPath {
				storePkg = dep.Types
				importsStore = true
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
	targets, err := resolveTriggerFlipTargets(storePkg, pkgsByPath, specs)
	if err != nil {
		return nil, err
	}
	return analyzePackages(selected, dir, targets, allow, checkStale), nil
}

func parseWantMarkers(src []byte) map[int]string {
	wants := make(map[int]string)
	lines := strings.Split(string(src), "\n")
	for i, line := range lines {
		idx := strings.Index(line, "// WANT")
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(line[idx+len("// WANT"):])
		rest = strings.TrimSpace(strings.TrimPrefix(rest, ":"))
		wants[i+1] = rest
	}
	return wants
}

func findingLine(finding string) (int, bool) {
	// Format: "<path>:<line>: <msg>"
	sep := strings.Index(finding, ": ")
	if sep < 0 {
		return 0, false
	}
	prefix := finding[:sep]
	colon := strings.LastIndexByte(prefix, ':')
	if colon < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(prefix[colon+1:])
	if err != nil {
		return 0, false
	}
	return n, true
}

func runSelfTest(repoRoot string, out io.Writer) int {
	fixturePath := filepath.Join(repoRoot, "hack", "checktriggerflip", "testdata", "selftest_fixture.go.txt")
	selfTestFixtureSrc, err := os.ReadFile(fixturePath)
	if err != nil {
		_, _ = fmt.Fprintf(out, "self-test read fixture %s: %v\n", fixturePath, err)
		return 2
	}
	wantByLine := parseWantMarkers(selfTestFixtureSrc)
	if len(wantByLine) == 0 {
		_, _ = fmt.Fprintf(out, "self-test FAIL: no // WANT markers found in %s\n", fixturePath)
		return 2
	}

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
	if err := os.WriteFile(filepath.Join(tmpDir, "selftest.go"), selfTestFixtureSrc, 0o600); err != nil {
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
	selfPkgPath := pkgs[0].PkgPath
	selfSpecs := []triggerFlipGateSpec{
		{
			pkgPath:   selfPkgPath,
			typeName:  "Server",
			method:    "agentAuthoringFlip",
			kind:      gateKindMethod,
			constPkg:  selfPkgPath,
			constName: "agentAuthoringFlipHandled",
			required:  true,
		},
		{
			pkgPath:   selfPkgPath,
			typeName:  "triggerServiceDeps",
			method:    "AgentAuthoringFlip",
			kind:      gateKindIfaceMethod,
			constPkg:  selfPkgPath,
			constName: "AgentAuthoringFlipHandled",
			required:  true,
		},
	}
	targets, err := resolveTriggerFlipTargets(storePkg, map[string]*types.Package{selfPkgPath: pkgs[0].Types}, selfSpecs)
	if err != nil {
		_, _ = fmt.Fprintf(out, "self-test resolve targets: %v\n", err)
		return 2
	}
	selfAllow := map[string]map[string]bool{
		filepath.ToSlash(filepath.Join(tmpDir, "selftest.go")): {
			"(*Server).badAllowListedWithRequest": true,
		},
	}
	findings := analyzePackages(pkgs, "", targets, selfAllow, false)

	gotByLine := make(map[int][]string)
	var unparsed []string
	for _, f := range findings {
		ln, ok := findingLine(f)
		if !ok {
			unparsed = append(unparsed, f)
			continue
		}
		gotByLine[ln] = append(gotByLine[ln], f)
	}
	var errs []string
	for _, u := range unparsed {
		errs = append(errs, fmt.Sprintf("unparsed finding: %s", u))
	}
	wantLines := make([]int, 0, len(wantByLine))
	for ln := range wantByLine {
		wantLines = append(wantLines, ln)
	}
	sort.Ints(wantLines)
	for _, ln := range wantLines {
		wantSubstr := wantByLine[ln]
		got := gotByLine[ln]
		if len(got) == 0 {
			errs = append(errs, fmt.Sprintf("line %d: missing expected finding (%q)", ln, wantSubstr))
			continue
		}
		if wantSubstr != "" {
			matched := false
			for _, g := range got {
				if strings.Contains(g, wantSubstr) {
					matched = true
					break
				}
			}
			if !matched {
				errs = append(errs, fmt.Sprintf("line %d: expected substring %q, got %v", ln, wantSubstr, got))
			}
		}
	}
	gotLines := make([]int, 0, len(gotByLine))
	for ln := range gotByLine {
		gotLines = append(gotLines, ln)
	}
	sort.Ints(gotLines)
	for _, ln := range gotLines {
		if _, ok := wantByLine[ln]; !ok {
			errs = append(errs, fmt.Sprintf("line %d: unexpected finding(s): %v", ln, gotByLine[ln]))
		}
	}
	if len(errs) > 0 {
		_, _ = fmt.Fprintf(out, "self-test FAIL (%d mismatch(es)):\n  %s\nAll findings:\n  %s\n",
			len(errs), strings.Join(errs, "\n  "), strings.Join(findings, "\n  "))
		return 1
	}
	_, _ = fmt.Fprintf(out, "check-trigger-flip self-test: PASS (%d/%d negative controls caught, positive controls clean)\n", len(wantByLine), len(wantByLine))
	return 0
}

func runWithSpecs(repoRoot, pattern string, specs []triggerFlipGateSpec, allow map[string]map[string]bool, checkStale bool, stdout, stderr io.Writer) int {
	findings, err := loadAndCheckWithSpecs(repoRoot, pattern, specs, allow, checkStale)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ABORT: %v\n", err)
		return 2
	}
	if len(findings) > 0 {
		_, _ = fmt.Fprintf(stderr, "FAIL: %d trigger-authoring-flip finding(s):\n", len(findings))
		for _, f := range findings {
			_, _ = fmt.Fprintf(stderr, "  %s\n", f)
		}
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "check-trigger-flip: PASS (all pkg/hub trigger write sites are dominated by an authoring-flip gate or are verified system-actor cascade/purge/backfill paths)")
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

	os.Exit(runWithSpecs(repoRoot, "./pkg/hub/...", defaultTriggerFlipGateSpecs(), nonAuthoringTriggerWriteAllowed, true, os.Stdout, os.Stderr))
}
