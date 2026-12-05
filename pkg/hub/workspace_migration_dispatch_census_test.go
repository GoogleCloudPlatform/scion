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
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hubLaunchDispatchMethods lists every dispatcher method that can start,
// create, or restart an agent container. Every non-test call in pkg/hub to one
// of these methods must be dominated by checkWorkspaceMigrationClaim and
// refreshAgentWorkspaceForDispatch (either directly in the same function or by
// running inside a guarded funnel).
var hubLaunchDispatchMethods = map[string]bool{
	"DispatchAgentStart":            true,
	"DispatchAgentStartWithOptions": true,
	"DispatchAgentRestart":          true,
	"DispatchAgentCreate":           true,
	"DispatchAgentCreateWithGather": true,
	"DispatchFinalizeEnv":           true,
}

// hubNonLaunchDispatchMethods lists AgentDispatcher methods that do not launch
// or restart a container (kept exhaustive against the AgentDispatcher interface
// in server.go so any new launch method added to AgentDispatcher is caught).
var hubNonLaunchDispatchMethods = map[string]bool{
	"DispatchAgentProvision":   true,
	"DispatchAgentReprovision": true,
	"DispatchAgentStop":        true,
	"DispatchAgentResetAuth":   true,
	"DispatchAgentDelete":      true,
	"DispatchAgentMessage":     true,
	"DispatchAgentLogs":        true,
	"DispatchAgentExec":        true,
	"DispatchCheckAgentPrompt": true,
}

// hubGuardedDispatchFunnels lists helper functions whose callback argument
// executes only after checkWorkspaceMigrationClaim and
// refreshAgentWorkspaceForDispatch have succeeded.
var hubGuardedDispatchFunnels = map[string]string{
	"createUnderClaim": "start_claim.go",
}

// hubLaunchDispatchExemptions is the explicit, tightly scoped allowlist of
// non-test pkg/hub functions that call a launch dispatch method without
// calling checkWorkspaceMigrationClaim directly in the same function.
var hubLaunchDispatchExemptions = map[string]string{
	"reincarnate_worker.go:runReincarnationWorker": "mutually excluded with workspace migration via commitReincarnateClaim and ReincarnationInFlight; still calls refreshAgentWorkspaceForDispatch before DispatchAgentStart",
}

// checkHubLaunchDispatchCensus scans parsed non-test pkg/hub files and returns
// a sorted list of unguarded launch-dispatch violations along with the set of
// allowlisted exemptions actually observed.
func checkHubLaunchDispatchCensus(files map[string]*ast.File) ([]string, map[string]bool) {
	var violations []string
	seenExempt := map[string]bool{}

	for slash, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			key := fmt.Sprintf("%s:%s", slash, fn.Name.Name)

			var ancestors []ast.Node
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if n == nil {
					if len(ancestors) > 0 {
						ancestors = ancestors[:len(ancestors)-1]
					}
					return false
				}
				ancestors = append(ancestors, n)

				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || !hubLaunchDispatchMethods[sel.Sel.Name] {
					return true
				}

				if enclosedInGuardedFunnel(ancestors[:len(ancestors)-1]) {
					return true
				}

				// startAgentCore guards its two complementary paths ahead of
				// dispatch: sd == nil calls reserveStartCapacity (which calls
				// beginStartDispatch), and opts.Dispatch != nil calls
				// checkWorkspaceMigrationClaim + refreshAgentWorkspaceForDispatch.
				if key == "start_claim.go:startAgentCore" {
					if startAgentCoreBranchesDominate(fn.Body, call) {
						return true
					}
					violations = append(violations, fmt.Sprintf("%s calls %s without complementary reserveStartCapacity (sd==nil) and checkWorkspaceMigrationClaim+refreshAgentWorkspaceForDispatch (opts.Dispatch!=nil) guards strictly before dispatch", key, sel.Sel.Name))
					return true
				}

				hasClaim := guardDominatesCall(fn.Body, call, "checkWorkspaceMigrationClaim")
				hasRefresh := guardDominatesCall(fn.Body, call, "refreshAgentWorkspaceForDispatch")

				if hasClaim && hasRefresh {
					return true
				}

				if _, exempt := hubLaunchDispatchExemptions[key]; exempt {
					seenExempt[key] = true
					if !hasRefresh {
						violations = append(violations, fmt.Sprintf("%s (allowlisted): missing dominating refreshAgentWorkspaceForDispatch before %s", key, sel.Sel.Name))
					}
					return true
				}

				var missing []string
				if !hasClaim {
					missing = append(missing, "checkWorkspaceMigrationClaim")
				}
				if !hasRefresh {
					missing = append(missing, "refreshAgentWorkspaceForDispatch")
				}
				violations = append(violations, fmt.Sprintf("%s calls %s without dominating %s before dispatch", key, sel.Sel.Name, strings.Join(missing, " and ")))
				return true
			})
		}
	}

	sort.Strings(violations)
	return uniqueSorted(violations), seenExempt
}

// blockStep records one enclosing BlockStmt and the index of the statement
// inside it that contains the target call.
type blockStep struct {
	block   *ast.BlockStmt
	stmtIdx int
}

// enclosingBlockChain returns the chain of (BlockStmt, stmtIdx) pairs from
// root down to the statement containing target, or nil if target is not found.
func enclosingBlockChain(root *ast.BlockStmt, target ast.Node) []blockStep {
	var chain []blockStep
	var walk func(node ast.Node) bool
	walk = func(node ast.Node) bool {
		if node == target {
			return true
		}
		if blk, ok := node.(*ast.BlockStmt); ok {
			for i, stmt := range blk.List {
				if nodeContains(stmt, target) {
					chain = append(chain, blockStep{block: blk, stmtIdx: i})
					return walk(stmt)
				}
			}
			return false
		}
		found := false
		ast.Inspect(node, func(child ast.Node) bool {
			if child == nil || child == node || found {
				return !found
			}
			if child == target {
				found = true
				return false
			}
			if blk, ok := child.(*ast.BlockStmt); ok {
				if nodeContains(blk, target) {
					found = walk(blk)
				}
				return false
			}
			return true
		})
		return found
	}
	if !walk(root) {
		return nil
	}
	return chain
}

func nodeContains(root, target ast.Node) bool {
	found := false
	ast.Inspect(root, func(n ast.Node) bool {
		if found {
			return false
		}
		if n == target {
			found = true
			return false
		}
		return true
	})
	return found
}

// guardDominatesCall reports whether guardName is guaranteed to execute on
// every control-flow path reaching target within root: it must appear in a
// statement strictly preceding target in an enclosing block of target, and
// not inside an optional branch that can be skipped without returning.
func guardDominatesCall(root *ast.BlockStmt, target *ast.CallExpr, guardName string) bool {
	chain := enclosingBlockChain(root, target)
	for _, step := range chain {
		for i := 0; i < step.stmtIdx; i++ {
			if stmtGuaranteesCall(step.block.List[i], guardName) {
				return true
			}
		}
	}
	return false
}

// stmtGuaranteesCall reports whether executing stmt unconditionally runs a
// call to methodName on every path that falls through to the next statement.
func stmtGuaranteesCall(stmt ast.Stmt, methodName string) bool {
	switch s := stmt.(type) {
	case *ast.ExprStmt:
		return exprCallsMethod(s.X, methodName)
	case *ast.AssignStmt:
		for _, rhs := range s.Rhs {
			if exprCallsMethod(rhs, methodName) {
				return true
			}
		}
		return false
	case *ast.DeclStmt:
		gd, ok := s.Decl.(*ast.GenDecl)
		if !ok {
			return false
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, v := range vs.Values {
				if exprCallsMethod(v, methodName) {
					return true
				}
			}
		}
		return false
	case *ast.BlockStmt:
		for _, inner := range s.List {
			if stmtGuaranteesCall(inner, methodName) {
				return true
			}
		}
		return false
	case *ast.IfStmt:
		// Init and Cond execute unconditionally before branching.
		if s.Init != nil && stmtGuaranteesCall(s.Init, methodName) {
			return true
		}
		if s.Cond != nil && exprCallsMethod(s.Cond, methodName) {
			return true
		}
		// Without an else branch, skipping the if-body reaches the next
		// statement without running the body's guards.
		if s.Else == nil {
			return false
		}
		bodyGuards := stmtGuaranteesCall(s.Body, methodName)
		elseGuards := stmtGuaranteesCall(s.Else, methodName)
		if bodyGuards && elseGuards {
			return true
		}
		// If one branch always terminates (returns) and the other branch
		// guarantees the guard, every path continuing past the if ran it.
		if bodyGuards && stmtAlwaysReturns(s.Else) {
			return true
		}
		if elseGuards && stmtAlwaysReturns(s.Body) {
			return true
		}
		return false
	default:
		return false
	}
}

func stmtAlwaysReturns(stmt ast.Stmt) bool {
	switch s := stmt.(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BlockStmt:
		for _, inner := range s.List {
			if stmtAlwaysReturns(inner) {
				return true
			}
		}
		return false
	case *ast.IfStmt:
		return s.Else != nil && stmtAlwaysReturns(s.Body) && stmtAlwaysReturns(s.Else)
	default:
		return false
	}
}

func exprCallsMethod(expr ast.Expr, methodName string) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		// Do not descend into nested function literals: defining a closure
		// does not execute its body.
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch f := call.Fun.(type) {
		case *ast.Ident:
			if f.Name == methodName {
				found = true
				return false
			}
		case *ast.SelectorExpr:
			if f.Sel.Name == methodName {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// startAgentCoreBranchesDominate verifies startAgentCore's complementary
// two-branch guard ahead of its dispatch calls:
//  1. an `if sd == nil` statement strictly before target that calls
//     reserveStartCapacity (which delegates to beginStartDispatch); and
//  2. an `if opts.Dispatch != nil` statement strictly before target that
//     unconditionally calls both checkWorkspaceMigrationClaim and
//     refreshAgentWorkspaceForDispatch inside its body.
func startAgentCoreBranchesDominate(root *ast.BlockStmt, target *ast.CallExpr) bool {
	chain := enclosingBlockChain(root, target)
	var sawReserveNil, sawInlineNonNil bool
	for _, step := range chain {
		for i := 0; i < step.stmtIdx; i++ {
			ifStmt, ok := step.block.List[i].(*ast.IfStmt)
			if !ok || ifStmt.Cond == nil {
				continue
			}
			bin, ok := ifStmt.Cond.(*ast.BinaryExpr)
			if !ok {
				continue
			}
			// Branch 1: if sd == nil { ... reserveStartCapacity ... }
			if bin.Op == token.EQL && isIdentNamed(bin.X, "sd") && isIdentNamed(bin.Y, "nil") {
				if stmtGuaranteesCall(ifStmt.Body, "reserveStartCapacity") {
					sawReserveNil = true
				}
			}
			// Branch 2: if opts.Dispatch != nil { ... checkWorkspaceMigrationClaim; refreshAgentWorkspaceForDispatch ... }
			if bin.Op == token.NEQ && isSelectorNamed(bin.X, "opts", "Dispatch") && isIdentNamed(bin.Y, "nil") {
				if stmtGuaranteesCall(ifStmt.Body, "checkWorkspaceMigrationClaim") &&
					stmtGuaranteesCall(ifStmt.Body, "refreshAgentWorkspaceForDispatch") {
					sawInlineNonNil = true
				}
			}
		}
	}
	return sawReserveNil && sawInlineNonNil
}

func isIdentNamed(expr ast.Expr, name string) bool {
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == name
}

func isSelectorNamed(expr ast.Expr, xName, selName string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	return ok && isIdentNamed(sel.X, xName) && sel.Sel.Name == selName
}

func enclosedInGuardedFunnel(ancestors []ast.Node) bool {
	sawFuncLit := false
	for i := len(ancestors) - 1; i >= 0; i-- {
		switch n := ancestors[i].(type) {
		case *ast.FuncLit:
			sawFuncLit = true
		case *ast.CallExpr:
			if !sawFuncLit {
				continue
			}
			switch f := n.Fun.(type) {
			case *ast.Ident:
				if _, ok := hubGuardedDispatchFunnels[f.Name]; ok {
					return true
				}
			case *ast.SelectorExpr:
				if _, ok := hubGuardedDispatchFunnels[f.Sel.Name]; ok {
					return true
				}
			}
		}
	}
	return false
}

func uniqueSorted(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// TestHubLaunchDispatchWorkspaceMigrationCensus enforces that every non-test
// pkg/hub call to a dispatcher method that can start, create, or restart an
// agent is dominated by checkWorkspaceMigrationClaim and
// refreshAgentWorkspaceForDispatch (directly or via a verified guarded funnel).
func TestHubLaunchDispatchWorkspaceMigrationCensus(t *testing.T) {
	// pkgmove:scan-covers guardScanSubdirs
	// Scans pkg/hub and every guardScanSubdirs area package so launch dispatch
	// callers remain guarded for workspace migration safety if moved out of hub.
	names, err := globGuardScanDirs(".", "*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for _, name := range names {
		slash := filepath.ToSlash(name)
		if strings.HasSuffix(slash, "_test.go") ||
			strings.HasPrefix(slash, "internal/hubstorefakes/") ||
			strings.HasPrefix(slash, "internal/hubtest/") ||
			strings.HasPrefix(slash, "internal/hubtestutil/") {
			continue
		}
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		f, err := parser.ParseFile(fset, name, src, 0)
		require.NoError(t, err)
		files[slash] = f
	}

	// 1. Verify AgentDispatcher interface methods are exhaustively classified.
	serverFile, ok := files["server.go"]
	require.True(t, ok, "server.go must be present")
	var ifaceMethods []string
	for _, decl := range serverFile.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name.Name != "AgentDispatcher" {
				continue
			}
			it, ok := ts.Type.(*ast.InterfaceType)
			require.True(t, ok, "AgentDispatcher must be an interface")
			for _, field := range it.Methods.List {
				for _, name := range field.Names {
					ifaceMethods = append(ifaceMethods, name.Name)
				}
			}
		}
	}
	require.NotEmpty(t, ifaceMethods, "AgentDispatcher methods must be found in server.go")
	for _, m := range ifaceMethods {
		if !hubLaunchDispatchMethods[m] && !hubNonLaunchDispatchMethods[m] {
			t.Errorf("AgentDispatcher method %q is not classified in hubLaunchDispatchMethods or hubNonLaunchDispatchMethods", m)
		}
	}

	// 2. Verify every guarded funnel itself calls checkWorkspaceMigrationClaim
	// and refreshAgentWorkspaceForDispatch.
	for funnelName, fileName := range hubGuardedDispatchFunnels {
		f, ok := files[fileName]
		require.True(t, ok, "funnel file %s must exist", fileName)
		var funnelFn *ast.FuncDecl
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == funnelName {
				funnelFn = fn
				break
			}
		}
		require.NotNil(t, funnelFn, "guarded funnel %s:%s must exist", fileName, funnelName)
		calls := hubFuncSelectorCalls(funnelFn)
		assert.True(t, calls["checkWorkspaceMigrationClaim"], "guarded funnel %s:%s must call checkWorkspaceMigrationClaim", fileName, funnelName)
		assert.True(t, calls["refreshAgentWorkspaceForDispatch"], "guarded funnel %s:%s must call refreshAgentWorkspaceForDispatch", fileName, funnelName)
	}

	// 3. Verify reserveStartCapacity -> beginStartDispatch calls both guards.
	startClaimFile, ok := files["start_claim.go"]
	require.True(t, ok, "start_claim.go must exist")
	var reserveFn *ast.FuncDecl
	for _, decl := range startClaimFile.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "reserveStartCapacity" {
			reserveFn = fn
			break
		}
	}
	require.NotNil(t, reserveFn, "reserveStartCapacity must exist")
	assert.True(t, hubFuncSelectorCalls(reserveFn)["beginStartDispatch"], "reserveStartCapacity must delegate to beginStartDispatch")

	startDispFile, ok := files["start_dispatch.go"]
	require.True(t, ok, "start_dispatch.go must exist")
	var beginFn *ast.FuncDecl
	for _, decl := range startDispFile.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "beginStartDispatch" {
			beginFn = fn
			break
		}
	}
	require.NotNil(t, beginFn, "beginStartDispatch must exist")
	beginCalls := hubFuncSelectorCalls(beginFn)
	assert.True(t, beginCalls["checkWorkspaceMigrationClaim"], "beginStartDispatch must call checkWorkspaceMigrationClaim")
	assert.True(t, beginCalls["refreshAgentWorkspaceForDispatch"], "beginStartDispatch must call refreshAgentWorkspaceForDispatch")

	// 4. Run the census over all non-test files and reject stale allowlist entries.
	violations, seenExempt := checkHubLaunchDispatchCensus(files)
	assert.Empty(t, violations, "unguarded broker launch dispatch call(s) found:\n%s", strings.Join(violations, "\n"))
	for key := range hubLaunchDispatchExemptions {
		assert.True(t, seenExempt[key], "stale exemption %q in hubLaunchDispatchExemptions was never seen; remove it", key)
	}

	// 5. Planted negatives:
	// (a) unguarded dispatch
	plantedUnguarded := `package hub
func (s *Server) sneakyLaunchDispatch(ctx context.Context, a *store.Agent) error {
	return s.GetDispatcher().DispatchAgentStart(ctx, a, "", false)
}
`
	pfUnguarded, err := parser.ParseFile(fset, "planted_unguarded.go", plantedUnguarded, 0)
	require.NoError(t, err)
	vUnguarded, _ := checkHubLaunchDispatchCensus(map[string]*ast.File{"planted_unguarded.go": pfUnguarded})
	require.Len(t, vUnguarded, 1, "planted unguarded dispatch must produce exactly one violation")
	assert.Contains(t, vUnguarded[0], "planted_unguarded.go:sneakyLaunchDispatch")
	assert.Contains(t, vUnguarded[0], "DispatchAgentStart")

	// (b) guards placed AFTER the dispatch call
	plantedAfter := `package hub
func (s *Server) guardsAfterDispatch(ctx context.Context, a *store.Agent) error {
	if err := s.GetDispatcher().DispatchAgentRestart(ctx, a); err != nil {
		return err
	}
	if err := s.checkWorkspaceMigrationClaim(ctx, a.ProjectID); err != nil {
		return err
	}
	return s.refreshAgentWorkspaceForDispatch(ctx, a)
}
`
	pfAfter, err := parser.ParseFile(fset, "planted_after.go", plantedAfter, 0)
	require.NoError(t, err)
	vAfter, _ := checkHubLaunchDispatchCensus(map[string]*ast.File{"planted_after.go": pfAfter})
	require.Len(t, vAfter, 1, "guards placed after dispatch must fail the census")
	assert.Contains(t, vAfter[0], "planted_after.go:guardsAfterDispatch")
	assert.Contains(t, vAfter[0], "DispatchAgentRestart")

	// (c) guards inside a non-dominating if-branch (no else, does not return)
	plantedBranch := `package hub
func (s *Server) guardsInOptionalBranch(ctx context.Context, a *store.Agent, check bool) error {
	if check {
		if err := s.checkWorkspaceMigrationClaim(ctx, a.ProjectID); err != nil {
			return err
		}
		if err := s.refreshAgentWorkspaceForDispatch(ctx, a); err != nil {
			return err
		}
	}
	return s.GetDispatcher().DispatchAgentStart(ctx, a, "", false)
}
`
	pfBranch, err := parser.ParseFile(fset, "planted_branch.go", plantedBranch, 0)
	require.NoError(t, err)
	vBranch, _ := checkHubLaunchDispatchCensus(map[string]*ast.File{"planted_branch.go": pfBranch})
	require.Len(t, vBranch, 1, "guards inside a non-dominating if-branch must fail the census")
	assert.Contains(t, vBranch[0], "planted_branch.go:guardsInOptionalBranch")
	assert.Contains(t, vBranch[0], "DispatchAgentStart")
}
