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
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// TestHoldOrDispatchCallSites (ptone/scion#7881, AC A2-3) scans every non-test
// .go file in pkg/hub (and guardScanSubdirs) and verifies that every call to
// dispatchWithBrokerRetry, dispatchMarkedAgentMessage, or DispatchAgentMessage
// is either:
//  1. Structurally enclosed inside a call to holdOrDispatch / holdOrDispatchMessage
//     (so persisted messages queue behind an active awaiting_session hold in
//     creation order instead of racing ahead of held messages),
//  2. The held-message re-drive dispatcher itself (message_hold_redrive.go), or
//  3. In nonRowDispatchExemptions with a documented reason why it never
//     dispatches a persisted store.Message row.
func TestHoldOrDispatchCallSites(t *testing.T) {
	nonRowDispatchExemptions := map[string]string{
		"broker_routing.go:dispatchMarkedAgentMessage:DispatchAgentMessage":      "marked delivery choke point around DispatchAgentMessage",
		"broker_routing.go:dispatchWithBrokerRetry:dispatchMarkedAgentMessage":   "primitive retry wrapper around dispatchMarkedAgentMessage",
		"messagebroker.go:publishDeliveryFailed:dispatchMarkedAgentMessage":      "ephemeral delivery-failure notice to sender; no store.Message row",
		"messagebroker.go:publishDeliveryDeferred:dispatchMarkedAgentMessage":    "ephemeral delivery-deferred notice to sender; no store.Message row",
		"messagebroker.go:publishDeliveryUnconfirmed:dispatchMarkedAgentMessage": "ephemeral delivery-unconfirmed notice to sender; no store.Message row",
		"notifications.go:dispatchToAgent:dispatchWithBrokerRetry":               "status/inbox notification fan-out (has its own notification_sweep retry); no store.Message row",
		"notification_sweep.go:retryDispatch:dispatchWithBrokerRetry":            "notification fan-out retry; no store.Message row",
		"reconcile.go:execDispatchMessage:dispatchMarkedAgentMessage":            "durable-intent replay of a cross-node message forward; the originating hub already ran holdOrDispatch (or intentionally bypassed it during hold re-drive, ptone/scion#9944)",
		"token_budget_breach.go:SendAgentNotice:dispatchWithBrokerRetry":         "ephemeral hub-authored quota exhaustion grace-period notice before suspend_and_pause/stop_and_pause; no store.Message row",
		"token_budget_breach.go:sendSuspendNotices:dispatchWithBrokerRetry":      "ephemeral hub-authored token budget exhaustion grace-period notice; no store.Message row",
	}

	hubDir := findHubDir(t)
	fset := token.NewFileSet()

	// pkgmove:scan-covers guardScanSubdirs
	// scanned through readGuardScanDirs; guards message-hold call sites across pkg/hub and subpackages.
	entries, err := readGuardScanDirs(hubDir)
	if err != nil {
		t.Fatalf("failed to read hub directory: %v", err)
	}

	seenExemptions := make(map[string]bool)
	gatedSites := 0

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fullPath := filepath.Join(hubDir, name)
		f, err := parser.ParseFile(fset, fullPath, nil, 0)
		if err != nil {
			t.Fatalf("failed to parse %s: %v", name, err)
		}

		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return false
			}
			stack = append(stack, n)

			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sym := extractCallSymbol(call)
			if sym != "dispatchWithBrokerRetry" && sym != "dispatchMarkedAgentMessage" && sym != "DispatchAgentMessage" {
				return true
			}

			pos := fset.Position(call.Pos())
			fn := enclosingFuncName(fset, f, pos.Offset)
			key := fmt.Sprintf("%s:%s:%s", name, fn, sym)

			// 1. Structurally gated by holdOrDispatch / holdOrDispatchMessage?
			if hasHoldGateAncestor(stack[:len(stack)-1]) {
				if _, alsoExempt := nonRowDispatchExemptions[key]; alsoExempt {
					t.Errorf("%s (line %d) is inside holdOrDispatch AND listed in nonRowDispatchExemptions — remove the exemption", key, pos.Line)
				}
				gatedSites++
				return true
			}

			// 2. Held-message re-drive loop itself?
			if name == "message_hold_redrive.go" && fn == "dispatchClaimedHeldMessage" {
				return true
			}

			// 3. Explicit non-row exemption?
			if _, exempt := nonRowDispatchExemptions[key]; exempt {
				seenExemptions[key] = true
				return true
			}

			t.Errorf("UNGATED message dispatch call site: %s at %s:%d\n"+
				"  Every persisted-message dispatch site must wrap %s in s.holdOrDispatch "+
				"(or p.holdOrDispatchMessage), or be justified in nonRowDispatchExemptions.",
				key, name, pos.Line, sym)
			return true
		})
	}

	if gatedSites < 13 {
		t.Errorf("expected at least 13 holdOrDispatch-gated call sites across pkg/hub, found %d", gatedSites)
	}
	for k := range nonRowDispatchExemptions {
		if !seenExemptions[k] {
			t.Errorf("STALE nonRowDispatchExemptions entry: %s — call site no longer exists or is now gated", k)
		}
	}
}

func hasHoldGateAncestor(ancestors []ast.Node) bool {
	for i := len(ancestors) - 1; i >= 0; i-- {
		call, ok := ancestors[i].(*ast.CallExpr)
		if !ok {
			continue
		}
		switch extractCallSymbol(call) {
		case "holdOrDispatch", "holdOrDispatchMessage":
			return true
		}
	}
	return false
}

// TestMessageHoldRedrive_MatchProvenanceASTPin pins both hubfire.FireRequest
// rebuild sites (checkReq and rebuildReq) in message_hold_redrive.go so each
// populates Match with trigger.MatchProvenanceFromStoredTrace(fire.RuleTrace, fire.DecidedDialect).
//
// Standing rule: any future Match consumer flowing through hold-redrive brings
// its own pre-rule and a runtime observation test.
func TestMessageHoldRedrive_MatchProvenanceASTPin(t *testing.T) {
	hubDir := findHubDir(t)
	fullPath := filepath.Join(hubDir, "message_hold_redrive.go")
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, fullPath, nil, 0)
	if err != nil {
		t.Fatalf("parse message_hold_redrive.go: %v", err)
	}

	const wantExpr = "trigger.MatchProvenanceFromStoredTrace(fire.RuleTrace, fire.DecidedDialect)"
	found := map[string]int{
		"checkReq":   0,
		"rebuildReq": 0,
	}

	ast.Inspect(f, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
			return true
		}
		lhsIdent, ok := assign.Lhs[0].(*ast.Ident)
		if !ok {
			return true
		}
		if _, tracked := found[lhsIdent.Name]; !tracked {
			return true
		}
		comp, ok := assign.Rhs[0].(*ast.CompositeLit)
		if !ok {
			return true
		}
		sel, ok := comp.Type.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkgIdent, ok := sel.X.(*ast.Ident)
		if !ok || pkgIdent.Name != "hubfire" || sel.Sel.Name != "FireRequest" {
			return true
		}

		found[lhsIdent.Name]++
		var matchExpr ast.Expr
		for _, elt := range comp.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			kIdent, ok := kv.Key.(*ast.Ident)
			if ok && kIdent.Name == "Match" {
				matchExpr = kv.Value
				break
			}
		}
		pos := fset.Position(comp.Pos())
		if matchExpr == nil {
			t.Errorf("%s at message_hold_redrive.go:%d is missing Match field (want %s)", lhsIdent.Name, pos.Line, wantExpr)
			return true
		}
		var buf bytes.Buffer
		if err := printer.Fprint(&buf, fset, matchExpr); err != nil {
			t.Fatalf("format Match expr for %s: %v", lhsIdent.Name, err)
		}
		if got := buf.String(); got != wantExpr {
			t.Errorf("%s at message_hold_redrive.go:%d sets Match = %q, want %q", lhsIdent.Name, pos.Line, got, wantExpr)
		}
		return true
	})

	for site, count := range found {
		if count != 1 {
			t.Errorf("expected exactly 1 hubfire.FireRequest literal assigned to %s in message_hold_redrive.go, found %d", site, count)
		}
	}
}
