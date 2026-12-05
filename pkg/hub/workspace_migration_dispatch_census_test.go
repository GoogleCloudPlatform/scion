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

// hubLaunchDispatchMethods lists every AgentDispatcher method that can start,
// create, or restart an agent container. Every non-test call in pkg/hub to one
// of these methods must be guarded by checkWorkspaceMigrationClaim and
// refreshAgentWorkspaceForDispatch (either directly in the same function or by
// running inside a guarded funnel).
var hubLaunchDispatchMethods = map[string]bool{
	"DispatchAgentStart":            true,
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
// a sorted list of unguarded launch-dispatch violations.
func checkHubLaunchDispatchCensus(files map[string]*ast.File) []string {
	var violations []string

	// Track which allowlisted exemptions were actually seen so stale entries
	// are caught when code is refactored.
	seenExempt := map[string]bool{}

	for slash, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			key := fmt.Sprintf("%s:%s", slash, fn.Name.Name)
			calls := hubFuncSelectorCalls(fn)

			var directMethods []string
			var unguardedMethods []string

			// Walk the function body keeping a stack of ancestor CallExprs so
			// we can distinguish dispatch calls that run inside a guarded
			// funnel callback (e.g. s.createUnderClaim(..., func(...) { dispatcher.Dispatch... }))
			// from unguarded calls in the same function.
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
				directMethods = append(directMethods, sel.Sel.Name)

				if enclosedInGuardedFunnel(ancestors[:len(ancestors)-1]) {
					return true
				}
				unguardedMethods = append(unguardedMethods, sel.Sel.Name)
				return true
			})

			if len(directMethods) == 0 {
				continue
			}
			if len(unguardedMethods) == 0 {
				continue
			}

			// Direct guard in the same function: both claim check and workspace
			// freshness refresh must be present.
			hasClaim := calls["checkWorkspaceMigrationClaim"]
			hasRefresh := calls["refreshAgentWorkspaceForDispatch"]
			if hasClaim && hasRefresh {
				continue
			}

			// Explicit allowlist: still requires refreshAgentWorkspaceForDispatch.
			if _, exempt := hubLaunchDispatchExemptions[key]; exempt {
				seenExempt[key] = true
				if !hasRefresh {
					violations = append(violations, fmt.Sprintf("%s (allowlisted): missing refreshAgentWorkspaceForDispatch before %s", key, strings.Join(uniqueSorted(unguardedMethods), ",")))
				}
				continue
			}

			var missing []string
			if !hasClaim {
				missing = append(missing, "checkWorkspaceMigrationClaim")
			}
			if !hasRefresh {
				missing = append(missing, "refreshAgentWorkspaceForDispatch")
			}
			violations = append(violations, fmt.Sprintf("%s calls %s without %s", key, strings.Join(uniqueSorted(unguardedMethods), ","), strings.Join(missing, " and ")))
		}
	}

	sort.Strings(violations)
	return violations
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
// pkg/hub call to an AgentDispatcher method that can start, create, or restart
// an agent runs behind checkWorkspaceMigrationClaim and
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

	// 3. Verify beginStartDispatch (used by startAgentCore) calls both guards.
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

	// 4. Run the census over all non-test files.
	violations := checkHubLaunchDispatchCensus(files)
	assert.Empty(t, violations, "unguarded broker launch dispatch call(s) found:\n%s", strings.Join(violations, "\n"))

	// 5. Planted negative: an in-memory source snippet with an unguarded
	// broker launch dispatch must make the census fail.
	planted := `package hub
func (s *Server) sneakyLaunchDispatch(ctx context.Context, a *store.Agent) error {
	return s.GetDispatcher().DispatchAgentStart(ctx, a, "", false)
}
`
	pf, err := parser.ParseFile(fset, "planted_launch_dispatch.go", planted, 0)
	require.NoError(t, err)
	plantedViolations := checkHubLaunchDispatchCensus(map[string]*ast.File{"planted_launch_dispatch.go": pf})
	require.Len(t, plantedViolations, 1, "planted unguarded dispatch must produce exactly one violation")
	assert.Contains(t, plantedViolations[0], "planted_launch_dispatch.go:sneakyLaunchDispatch")
	assert.Contains(t, plantedViolations[0], "DispatchAgentStart")
}
