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

package lifecycleevents

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// TestRunClosureRulesMatchesDerive inspects derive.go via go/ast to ensure that
// every transition capable of setting Planned.ClosesOpenRun or
// Planned.ClosesSegment in Derive is declared in RunClosureRules, and that
// RunClosureRules contains no extra transitions.
func TestRunClosureRulesMatchesDerive(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	derivePath := filepath.Join(filepath.Dir(thisFile), "derive.go")

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, derivePath, nil, 0)
	if err != nil {
		t.Fatalf("parse derive.go: %v", err)
	}

	constMap := map[string]string{
		"TransitionCreated":         telemetrycontract.TransitionCreated,
		"TransitionLaunchAccepted":  telemetrycontract.TransitionLaunchAccepted,
		"TransitionConfigured":      telemetrycontract.TransitionConfigured,
		"TransitionStarted":         telemetrycontract.TransitionStarted,
		"TransitionActivityChanged": telemetrycontract.TransitionActivityChanged,
		"TransitionLaunchFailed":    telemetrycontract.TransitionLaunchFailed,
		"TransitionMetadataChanged": telemetrycontract.TransitionMetadataChanged,
		"TransitionStopped":         telemetrycontract.TransitionStopped,
		"TransitionHalted":          telemetrycontract.TransitionHalted,
		"TransitionReincarnated":    telemetrycontract.TransitionReincarnated,
		"TransitionDeleted":         telemetrycontract.TransitionDeleted,
		"TransitionRestored":        telemetrycontract.TransitionRestored,
		"TransitionResynced":        telemetrycontract.TransitionResynced,
	}

	extractTransition := func(cl *ast.CompositeLit) (string, bool) {
		for _, elt := range cl.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			k, ok := kv.Key.(*ast.Ident)
			if !ok || k.Name != "Transition" {
				continue
			}
			sel, ok := kv.Value.(*ast.SelectorExpr)
			if !ok {
				continue
			}
			if val, exists := constMap[sel.Sel.Name]; exists {
				return val, true
			}
			t.Errorf("unrecognized transition constant %s at %s", sel.Sel.Name, fset.Position(kv.Pos()))
		}
		return "", false
	}

	hasClosureField := func(cl *ast.CompositeLit) bool {
		for _, elt := range cl.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			k, ok := kv.Key.(*ast.Ident)
			if ok && (k.Name == "ClosesOpenRun" || k.Name == "ClosesSegment") {
				return true
			}
		}
		return false
	}

	foundInDerive := make(map[string]bool)

	// 1. Direct Planned{..., ClosesOpenRun: ..., ClosesSegment: ...} literals.
	// 2. terminal(Planned{Transition: ...}) calls (terminal sets ClosesSegment = s).
	// 3. Stmt sequences in deriveHint where add(Planned{Transition: ...}) is
	//    followed by a block setting ClosesSegment = true.
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CompositeLit:
			if ident, ok := node.Type.(*ast.Ident); ok && ident.Name == "Planned" && hasClosureField(node) {
				if tr, ok := extractTransition(node); ok {
					foundInDerive[tr] = true
				}
			}
		case *ast.CallExpr:
			if ident, ok := node.Fun.(*ast.Ident); ok && ident.Name == "terminal" && len(node.Args) == 1 {
				if cl, ok := node.Args[0].(*ast.CompositeLit); ok {
					if tr, ok := extractTransition(cl); ok {
						foundInDerive[tr] = true
					}
				}
			}
		case *ast.CaseClause:
			var lastAdded string
			for _, stmt := range node.Body {
				ast.Inspect(stmt, func(sub ast.Node) bool {
					if call, ok := sub.(*ast.CallExpr); ok {
						if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "add" && len(call.Args) == 1 {
							if cl, ok := call.Args[0].(*ast.CompositeLit); ok {
								if tr, ok := extractTransition(cl); ok {
									lastAdded = tr
								}
							}
						}
					}
					if assign, ok := sub.(*ast.AssignStmt); ok {
						for _, lhs := range assign.Lhs {
							if sel, ok := lhs.(*ast.SelectorExpr); ok && (sel.Sel.Name == "ClosesSegment" || sel.Sel.Name == "ClosesOpenRun") {
								if lastAdded != "" {
									foundInDerive[lastAdded] = true
								}
							}
						}
					}
					return true
				})
			}
		}
		return true
	})

	rules := RunClosureRules()
	declared := make(map[string]RunClosureRule, len(rules))
	for _, r := range rules {
		if _, dup := declared[r.Transition]; dup {
			t.Errorf("duplicate transition %q in RunClosureRules", r.Transition)
		}
		declared[r.Transition] = r
		if !foundInDerive[r.Transition] {
			t.Errorf("RunClosureRules declares %q, which does not set ClosesOpenRun/ClosesSegment in derive.go", r.Transition)
		}
	}
	for tr := range foundInDerive {
		if _, ok := declared[tr]; !ok {
			t.Errorf("derive.go closes a segment with transition %q, which is missing from RunClosureRules()", tr)
		}
	}
	if !declared[telemetrycontract.TransitionDeleted].RequiresSegmentMetadataRevision {
		t.Error("deleted closure rule must set RequiresSegmentMetadataRevision = true")
	}
}

// TestRunClosureRulesMatchesDeriveBehavior exercises Derive across every
// operation, phase pair, hint, and cause combination (independent of AST code
// shape) and asserts that every planned event with ClosesOpenRun or
// ClosesSegment is declared in RunClosureRules().
func TestRunClosureRulesMatchesDeriveBehavior(t *testing.T) {
	rules := RunClosureRules()
	declared := make(map[string]RunClosureRule, len(rules))
	for _, r := range rules {
		declared[r.Transition] = r
	}

	seen := make(map[string]bool)
	ops := []store.AgentWriteOp{
		store.AgentWriteCreate, store.AgentWriteUpdate, store.AgentWriteStatus,
		store.AgentWriteLaunch, store.AgentWriteRunID, store.AgentWriteDeletion,
		store.AgentWriteRestartStopLeg, store.AgentWriteSoftDelete,
		store.AgentWriteHardDelete, store.AgentWriteProjectDelete, store.AgentWritePurge,
	}
	phases := []string{"", "created", "provisioning", "running", "stopped", "error", "halted"}
	hints := []Hint{
		{},
		{Kind: HintLaunchEnd, EndReason: telemetrycontract.EndReasonTimedOut},
		{Kind: HintLaunchEnd, EndReason: telemetrycontract.EndReasonFailed, OmitLaunchID: true},
		{Kind: HintRestartFailed},
		{Kind: HintRestartStopLeg, StopLegRunID: "r1"},
	}
	causes := []Cause{
		{},
		{Kind: CauseCreateFailed, Stage: "provision"},
		{Kind: CauseCreateRolledBack, Stage: "provision"},
	}
	cursors := []CursorFacts{
		{Exists: true, OpenRun: "r1", FingerprintMatches: true},
		{Exists: true, OpenRun: "r1", FingerprintMatches: false},
	}

	for _, op := range ops {
		for _, bp := range phases {
			for _, ap := range phases {
				for _, h := range hints {
					for _, c := range causes {
						for _, cur := range cursors {
							f := Facts{
								Op:          op,
								HasBefore:   bp != "",
								HasAfter:    ap != "" && op != store.AgentWriteHardDelete && op != store.AgentWriteProjectDelete && op != store.AgentWritePurge,
								BeforePhase: bp,
								AfterPhase:  ap,
								BeforeRunID: "r1",
								AfterRunID:  "r1",
								Cursor:      cur,
								Hint:        h,
								Cause:       c,
							}
							plan := Derive(f)
							for _, p := range plan.Events {
								if p.ClosesOpenRun || p.ClosesSegment {
									seen[p.Transition] = true
									if _, ok := declared[p.Transition]; !ok {
										t.Errorf("Derive(%+v) closed segment with undeclared transition %q", f, p.Transition)
									}
								}
							}
						}
					}
				}
			}
		}
	}

	for tr := range declared {
		if !seen[tr] {
			t.Errorf("declared RunClosureRule %q was never observed closing a segment in Derive sweep", tr)
		}
	}
}
