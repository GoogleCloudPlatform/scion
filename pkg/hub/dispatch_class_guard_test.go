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
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// dispatchClassGuardAllowed pins every non-test pkg/hub site that compares
// against store.TriggerActionDispatchAgent / "dispatch_agent" or embeds it in
// an ActionTypes filter. Any new authority, safety, limits, or claim branch
// MUST use trigger.ActionIsDispatchClass / actionSpecIsDispatchClass instead
// of adding a type-keyed check (ptone/scion#10795, 994-rescope §6.13).
var dispatchClassGuardAllowed = map[seamCallerSite]string{
	// Predicate definitions themselves.
	{file: "pkg/hub/trigger/source_policy.go", fn: "ActionIsDispatchClass"}: "canonical dispatch-class predicate definition",
	{file: "pkg/hub/handlers_triggers.go", fn: "actionSpecIsDispatchClass"}: "authoring TriggerActionSpec twin of ActionIsDispatchClass",

	// Trigger authoring dispatch switches (payload decoding & per-type validation).
	{file: "pkg/hub/handlers_triggers.go", fn: "(*Server).authorizeTriggerActionSpecs"}:          "routes dispatch_agent specs to dispatch_agent authoring validator; message case handles offline=start separately",
	{file: "pkg/hub/handlers_triggers.go", fn: "validateTriggerActionCrossFields"}:               "per-action-type cross-field schema validation switch",
	{file: "pkg/hub/handlers_triggers.go", fn: "(*Server).authorizeStoredTriggerAction"}:         "routes stored dispatch_agent actions on resume; message case handles offline=start separately",
	{file: "pkg/hub/handlers_triggers.go", fn: "(*Server).updateTriggerCore"}:                    "validates action.type enum membership on trigger PATCH",
	{file: "pkg/hub/rule_proposals.go", fn: "validateTriggerActionSpecsSubmissionOnly"}:          "validates action.type enum membership on rule proposal submission",
	{file: "pkg/hub/action_dispatch_agent.go", fn: "dispatchInputsFromTriggerActions"}:           "extracts DispatchAgentEventPayload inputs for dispatch_agent role-change audit pairing",
	{file: "pkg/hub/action_dispatch_agent.go", fn: "dispatchInputsFromTriggerActionSpecs"}:       "extracts TriggerActionSpec inputs for dispatch_agent role-change audit pairing",
	{file: "pkg/hub/action_dispatch_agent.go", fn: "(*Server).emitTriggerAgentRoleChangeAudits"}: "emits dispatch_agent role-change audit records for paired dispatch actions",

	// Presentation, simulation, render, metrics, and error sanitization.
	{file: "pkg/hub/handlers_trigger_simulate.go", fn: "summarizeActionPreviewNote"}: "presentation-only action preview summary switch",
	{file: "pkg/hub/handlers_trigger_render.go", fn: "(*Server).renderTrigger"}:      "decodes DispatchAgentEventPayload for dry-run template render",
	{file: "pkg/hub/trigger_response.go", fn: "buildTriggerActionSpec"}:              "decodes DispatchAgentEventPayload into API TriggerActionSpec",
	{file: "pkg/hub/trigger_metrics.go", fn: "normalizeTriggerActionLabel"}:          "normalizes Prometheus action_type metric label cardinality",
	{file: "pkg/hub/trigger_dispatch.go", fn: "sanitizeTriggerFireError"}:            "sanitizes raw fire error text per action type",
	{file: "pkg/hub/firecore_action.go", fn: "fireAuthorityRefusalText"}:             "formats scheduled-event refusal text for dispatch_agent schedules",

	// Scheduled events & schedules (separate feature's eventType values, not trigger actions).
	{file: "pkg/hub/raw_tombstone.go", fn: "(*Server).validateScheduledEventPayloadJSON"}:     "validates scheduled-event payload JSON by eventType",
	{file: "pkg/hub/handlers_scheduled_events.go", fn: "(*Server).createScheduledEvent"}:      "scheduled-event create handler (eventType, not trigger action)",
	{file: "pkg/hub/handlers_scheduled_exec.go", fn: "(*Server).scheduledEventTypeSupported"}: "scheduled-event type allowlist",
	{file: "pkg/hub/handlers_schedules.go", fn: "(*Server).createSchedule"}:                   "schedule create handler (eventType, not trigger action)",
	{file: "pkg/hub/handlers_schedules.go", fn: "(*Server).updateSchedule"}:                   "schedule update handler (eventType, not trigger action)",
	{file: "pkg/hub/handlers_schedules.go", fn: "(*Server).resumeSchedule"}:                   "schedule resume handler (eventType, not trigger action)",
	{file: "pkg/hub/handlers_schedules.go", fn: "(*Server).runScheduleNow"}:                   "schedule run-now handler (eventType, not trigger action)",
}

// TestDispatchClassGuard_NoRawDispatchAgentChecks scans non-test Go files under
// pkg/hub for type-keyed comparisons against store.TriggerActionDispatchAgent or
// "dispatch_agent" (in ==/!=, switch case clauses, or ActionTypes composite
// literals) and fails on any site outside dispatchClassGuardAllowed.
func TestDispatchClassGuard_NoRawDispatchAgentChecks(t *testing.T) {
	root := c1FindRepoRoot(t)
	hubRoot := filepath.Join(root, "pkg", "hub")

	violations, observed, filesScanned, err := scanTreeForRawDispatchAgentChecks(root, hubRoot, dispatchClassGuardAllowed)
	if err != nil {
		t.Fatalf("scanning %s: %v", hubRoot, err)
	}
	if filesScanned == 0 {
		t.Fatal("dispatch-class guard scanned 0 production .go files")
	}

	// Ensure every allowlisted entry is actually observed so stale entries fail loudly.
	for site := range dispatchClassGuardAllowed {
		if observed[site] == 0 {
			violations = append(violations, fmt.Sprintf(
				"stale allowlist entry %s (%s): 0 references observed",
				site.file, site.fn,
			))
		}
	}

	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("dispatch-class guard violations (use trigger.ActionIsDispatchClass / actionSpecIsDispatchClass or add justified allowlist entry):\n%s",
			strings.Join(violations, "\n"))
	}

	t.Run("self_test", func(t *testing.T) {
		tmpRoot := t.TempDir()
		fixturePath := filepath.Join(tmpRoot, "pkg", "hub", "sample.go")
		if err := os.MkdirAll(filepath.Dir(fixturePath), 0o755); err != nil {
			t.Fatal(err)
		}
		src := `package hub

func badBinaryConst(t string) bool {
	return t == store.TriggerActionDispatchAgent // WANT
}

func badBinaryLit(t string) bool {
	return t != "dispatch_agent" // WANT
}

func badSwitchCase(t string) bool {
	switch t {
	case store.TriggerActionDispatchAgent: // WANT
		return true
	}
	return false
}

func badActionTypesFilter() any {
	return store.TriggerFilter{
		ActionTypes: []string{store.TriggerActionDispatchAgent, store.TriggerActionExec}, // WANT
	}
}

func goodPredicate(a store.TriggerAction) bool {
	return trigger.ActionIsDispatchClass(a)
}

func allowlistedSite(t string) bool {
	return t == store.TriggerActionDispatchAgent
}
`
		if err := os.WriteFile(fixturePath, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}

		// Collect every // WANT line number from the fixture.
		wantLines := make(map[int]bool)
		for idx, line := range strings.Split(src, "\n") {
			if strings.Contains(line, "// WANT") {
				wantLines[idx+1] = true
			}
		}
		if len(wantLines) != 4 {
			t.Fatalf("expected 4 // WANT lines in self_test fixture, got %d", len(wantLines))
		}

		allow := map[seamCallerSite]string{
			{file: "pkg/hub/sample.go", fn: "allowlistedSite"}: "test allowlist",
		}
		gotViolations, gotObserved, scanned, err := scanTreeForRawDispatchAgentChecks(tmpRoot, filepath.Join(tmpRoot, "pkg", "hub"), allow)
		if err != nil {
			t.Fatalf("self_test scan error: %v", err)
		}
		if scanned != 1 {
			t.Fatalf("self_test scanned %d files, want 1", scanned)
		}
		if gotObserved[seamCallerSite{file: "pkg/hub/sample.go", fn: "allowlistedSite"}] != 1 {
			t.Fatalf("expected allowlistedSite to be observed once, got %d",
				gotObserved[seamCallerSite{file: "pkg/hub/sample.go", fn: "allowlistedSite"}])
		}

		gotLines := make(map[int]bool)
		for _, v := range gotViolations {
			// Format: "pkg/hub/sample.go:<line> (<fn>): ..."
			colonIdx := strings.Index(v, ":")
			spaceIdx := strings.Index(v, " ")
			if colonIdx < 0 || spaceIdx < colonIdx {
				t.Fatalf("unexpected violation format: %q", v)
			}
			ln, err := strconv.Atoi(v[colonIdx+1 : spaceIdx])
			if err != nil {
				t.Fatalf("parse line in %q: %v", v, err)
			}
			gotLines[ln] = true
		}

		for ln := range wantLines {
			if !gotLines[ln] {
				t.Errorf("self_test missed expected violation on line %d (got violations: %v)", ln, gotViolations)
			}
		}
		for ln := range gotLines {
			if !wantLines[ln] {
				t.Errorf("self_test reported unexpected violation on line %d (got violations: %v)", ln, gotViolations)
			}
		}
	})
}

func scanTreeForRawDispatchAgentChecks(
	repoRoot, scanRoot string,
	allowed map[seamCallerSite]string,
) (violations []string, observed map[seamCallerSite]int, filesScanned int, err error) {
	observed = make(map[seamCallerSite]int)
	fset := token.NewFileSet()

	walkErr := filepath.WalkDir(scanRoot, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		filesScanned++

		rel, rErr := filepath.Rel(repoRoot, path)
		if rErr != nil {
			return rErr
		}
		rel = filepath.ToSlash(rel)

		f, pErr := parser.ParseFile(fset, path, nil, 0)
		if pErr != nil {
			return fmt.Errorf("parse %s: %w", rel, pErr)
		}

		recordSite := func(pos token.Pos, fnName, detail string) {
			site := seamCallerSite{file: rel, fn: fnName}
			if _, ok := allowed[site]; ok {
				observed[site]++
				return
			}
			p := fset.Position(pos)
			violations = append(violations, fmt.Sprintf("%s:%d (%s): %s", rel, p.Line, fnName, detail))
		}

		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fnName := dispatchGuardFuncName(fd)
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.BinaryExpr:
					if node.Op == token.EQL || node.Op == token.NEQ {
						if isDispatchAgentExpr(node.X) || isDispatchAgentExpr(node.Y) {
							recordSite(node.Pos(), fnName, "raw comparison against dispatch_agent action type")
						}
					}
				case *ast.CaseClause:
					for _, expr := range node.List {
						if isDispatchAgentExpr(expr) {
							recordSite(expr.Pos(), fnName, "raw switch case on dispatch_agent action type")
							break
						}
					}
				case *ast.KeyValueExpr:
					if id, ok := node.Key.(*ast.Ident); ok && id.Name == "ActionTypes" {
						if exprContainsDispatchAgent(node.Value) {
							recordSite(node.Pos(), fnName, "ActionTypes filter hardcodes dispatch_agent instead of ActionIsDispatchClass predicate")
						}
					}
				}
				return true
			})
		}
		return nil
	})
	return violations, observed, filesScanned, walkErr
}

func dispatchGuardFuncName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	recv := fd.Recv.List[0].Type
	switch t := recv.(type) {
	case *ast.StarExpr:
		if id, ok := t.X.(*ast.Ident); ok {
			return fmt.Sprintf("(*%s).%s", id.Name, fd.Name.Name)
		}
	case *ast.Ident:
		return fmt.Sprintf("(%s).%s", t.Name, fd.Name.Name)
	}
	return fd.Name.Name
}

func isDispatchAgentExpr(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.SelectorExpr:
		return e.Sel != nil && e.Sel.Name == "TriggerActionDispatchAgent"
	case *ast.Ident:
		return e.Name == "TriggerActionDispatchAgent"
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			s, err := strconv.Unquote(e.Value)
			return err == nil && s == "dispatch_agent"
		}
	}
	return false
}

func exprContainsDispatchAgent(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		if e, ok := n.(ast.Expr); ok && isDispatchAgentExpr(e) {
			found = true
			return false
		}
		return true
	})
	return found
}
