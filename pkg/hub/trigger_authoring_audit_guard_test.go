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

// TestTriggerAuthoringAudit_AllWriteSitesUseHelper enforces the ptone/scion#9827
// structural invariant across pkg/hub/...:
//
//  1. Every production call to CreateTrigger, UpdateTrigger, or
//     UpdateTriggerStatus under pkg/hub/... (excluding testsupport
//     pkg/hub/internal/hubstorefakes) must live inside a function that also
//     calls WriteTriggerAuthoringAudit (or Service.writeTriggerAuthoringAudit),
//     OR be listed in the explicit, stale-checked pause/cascade/purge
//     allow-list.
//  2. No production code outside pkg/hub/triggerhandlers/trigger_audit.go
//     may construct a MutationAuditRecord with kind trigger_create,
//     trigger_update, trigger_resume, or trigger_normalise.
//  3. WriteTriggerAuthoringAudit itself must never call any trigger-mutating
//     store method (CreateTrigger, UpdateTrigger, UpdateTriggerStatus,
//     DeleteTrigger, DeleteTriggersByProject).
//  4. Stale allow-list check: every allow-listed entry must match at least one
//     guarded call in the real tree.
func TestTriggerAuthoringAudit_AllWriteSitesUseHelper(t *testing.T) {
	root := trigGuardFindRepoRoot(t)
	allowList := defaultTriggerAuthoringAuditAllowList()

	violations, observed, filesScanned, err := scanTreeForTriggerAuthoringAudit(root, allowList, true)
	if err != nil {
		t.Fatalf("scanning repository from %s: %v", root, err)
	}
	if filesScanned == 0 {
		t.Fatal("trigger authoring audit guard scanned 0 production .go files")
	}

	// Confirm the guard actually saw the six expected audited authoring/backfill sites.
	expectedAudited := []string{
		"pkg/hub/triggerhandlers/handlers_triggers.go:(Service).CreateTriggerCore",
		"pkg/hub/handlers_webhook_endpoints.go:(*Server).createWebhookEndpoint",
		"pkg/hub/triggerhandlers/handlers_triggers.go:(Service).UpdateTriggerCore",
		"pkg/hub/triggerhandlers/handlers_triggers.go:(Service).ResumeTriggerCore",
		"pkg/hub/triggerhandlers/trigger_pr_close_pause.go:(Service).resumePRClosedTrigger",
		"pkg/hub/trigger_installation_role_backfill.go:(*Server).BackfillInstallationTriggerAgentRoles",
	}
	for _, key := range expectedAudited {
		if !observed[key] {
			violations = append(violations, fmt.Sprintf("expected audited trigger write site %s was not observed", key))
		}
	}

	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("trigger authoring audit guard violations:\n%s", strings.Join(violations, "\n"))
	}

	t.Run("negative_control_bypass_create_trigger", func(t *testing.T) {
		dir := t.TempDir()
		triggerAuditWriteSyntheticFile(t, dir, "pkg/hub/rogue_create.go", `package hub
func rogueCreate(tx any) {
	_ = tx.(interface{ CreateTrigger(any, any) error }).CreateTrigger(nil, nil)
}
`)
		got, _, _, sErr := scanTreeForTriggerAuthoringAudit(dir, map[string]bool{}, false)
		if sErr != nil {
			t.Fatalf("scan synthetic tree: %v", sErr)
		}
		if !triggerAuditContainsSubstring(got, "rogue_create.go:rogueCreate") || !triggerAuditContainsSubstring(got, "CreateTrigger") {
			t.Fatalf("expected negative control to catch CreateTrigger bypass, got violations: %v", got)
		}
	})

	t.Run("negative_control_bypass_update_trigger", func(t *testing.T) {
		dir := t.TempDir()
		triggerAuditWriteSyntheticFile(t, dir, "pkg/hub/triggerhandlers/rogue_update.go", `package triggerhandlers
func (svc Service) rogueUpdate(tx any) {
	_ = tx.(interface{ UpdateTrigger(any, any, any, int64, any) error }).UpdateTrigger(nil, nil, nil, 1, nil)
}
`)
		got, _, _, sErr := scanTreeForTriggerAuthoringAudit(dir, map[string]bool{}, false)
		if sErr != nil {
			t.Fatalf("scan synthetic tree: %v", sErr)
		}
		if !triggerAuditContainsSubstring(got, "rogue_update.go:(Service).rogueUpdate") || !triggerAuditContainsSubstring(got, "UpdateTrigger") {
			t.Fatalf("expected negative control to catch UpdateTrigger bypass, got violations: %v", got)
		}
	})

	t.Run("negative_control_bypass_update_trigger_status", func(t *testing.T) {
		dir := t.TempDir()
		triggerAuditWriteSyntheticFile(t, dir, "pkg/hub/triggerhandlers/rogue_resume.go", `package triggerhandlers
func (svc Service) rogueResume(tx any) {
	_, _ = tx.(interface{ UpdateTriggerStatus(any, string, string, string, int64) (int64, error) }).UpdateTriggerStatus(nil, "id", "active", "", 1)
}
`)
		got, _, _, sErr := scanTreeForTriggerAuthoringAudit(dir, map[string]bool{}, false)
		if sErr != nil {
			t.Fatalf("scan synthetic tree: %v", sErr)
		}
		if !triggerAuditContainsSubstring(got, "rogue_resume.go:(Service).rogueResume") || !triggerAuditContainsSubstring(got, "UpdateTriggerStatus") {
			t.Fatalf("expected negative control to catch UpdateTriggerStatus bypass, got violations: %v", got)
		}
	})

	t.Run("negative_control_direct_audit_literal_outside_helper", func(t *testing.T) {
		dir := t.TempDir()
		triggerAuditWriteSyntheticFile(t, dir, "pkg/hub/rogue_audit.go", `package hub
type MutationAuditRecord struct { MutationType string }
func rogueAudit() any {
	return &MutationAuditRecord{MutationType: "trigger_create"}
}
`)
		got, _, _, sErr := scanTreeForTriggerAuthoringAudit(dir, map[string]bool{}, false)
		if sErr != nil {
			t.Fatalf("scan synthetic tree: %v", sErr)
		}
		if !triggerAuditContainsSubstring(got, "rogue_audit.go:rogueAudit") || !triggerAuditContainsSubstring(got, "trigger_create") {
			t.Fatalf("expected negative control to catch direct trigger_create audit outside helper, got violations: %v", got)
		}
	})

	t.Run("negative_control_stale_allowlist_entry", func(t *testing.T) {
		dir := t.TempDir()
		triggerAuditWriteSyntheticFile(t, dir, "pkg/hub/empty.go", `package hub
func noop() {}
`)
		got, _, _, sErr := scanTreeForTriggerAuthoringAudit(dir, map[string]bool{
			"pkg/hub/vanished.go:(*Server).vanishedPause": true,
		}, true)
		if sErr != nil {
			t.Fatalf("scan synthetic tree: %v", sErr)
		}
		if !triggerAuditContainsSubstring(got, "stale allow-list entry") || !triggerAuditContainsSubstring(got, "vanishedPause") {
			t.Fatalf("expected negative control to catch stale allow-list entry, got violations: %v", got)
		}
	})
}

// defaultTriggerAuthoringAuditAllowList lists the ONLY non-audited
// CreateTrigger / UpdateTrigger / UpdateTriggerStatus writers under pkg/hub/...:
// pause, cascade, and purge sites whose audit behavior is outside #9827's scope.
func defaultTriggerAuthoringAuditAllowList() map[string]bool {
	return map[string]bool{
		// User/proposal pause: keeps existing trigger_pause audit record.
		"pkg/hub/triggerhandlers/handlers_triggers.go:(Service).PauseTriggerCore": true,
		// System auto-pause (creator/target/PR-close deletion cascade).
		"pkg/hub/triggerhandlers/trigger_creator_pause.go:(Service).PauseTriggerWithReason": true,
	}
}

var (
	triggerAuditGuardedMutators = map[string]bool{
		"CreateTrigger":       true,
		"UpdateTrigger":       true,
		"UpdateTriggerStatus": true,
	}
	triggerAuditForbiddenInHelper = map[string]bool{
		"CreateTrigger":           true,
		"UpdateTrigger":           true,
		"UpdateTriggerStatus":     true,
		"DeleteTrigger":           true,
		"DeleteTriggersByProject": true,
	}
	triggerAuditKindLiterals = map[string]bool{
		"trigger_create":    true,
		"trigger_update":    true,
		"trigger_resume":    true,
		"trigger_normalise": true,
	}
	triggerAuditKindIdents = map[string]bool{
		"TriggerMutationTypeCreate":    true,
		"TriggerMutationTypeUpdate":    true,
		"TriggerMutationTypeResume":    true,
		"TriggerMutationTypeNormalise": true,
	}
)

func scanTreeForTriggerAuthoringAudit(
	root string,
	allowList map[string]bool,
	checkStale bool,
) (violations []string, observedAudited map[string]bool, filesScanned int, err error) {
	observedAudited = make(map[string]bool)
	usedAllow := make(map[string]bool)
	hubDir := filepath.Join(root, "pkg", "hub")

	fset := token.NewFileSet()
	// pkgmove:scan-covers pkg/hub/...
	// Reason: recursively walks every subdirectory of pkg/hub (skipping only testsupport internal/hubstorefakes) to enforce single-writer trigger authoring audit coverage.
	walkErr := filepath.WalkDir(hubDir, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		rel, rErr := filepath.Rel(root, path)
		if rErr != nil {
			return rErr
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			// Skip testsupport store fakes package (verified testsupport in hack/areadag/dag.txt).
			if rel == "pkg/hub/internal/hubstorefakes" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		filesScanned++
		file, pErr := parser.ParseFile(fset, path, nil, 0)
		if pErr != nil {
			return fmt.Errorf("parse %s: %w", rel, pErr)
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			declKey := rel + ":" + triggerAuditDeclKey(fn)

			var mutatorCalls []string
			hasAuditHelperCall := false

			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CallExpr:
					name := triggerAuditCalleeName(node.Fun)
					if name == "WriteTriggerAuthoringAudit" {
						hasAuditHelperCall = true
					}
					if rel == "pkg/hub/triggerhandlers/trigger_audit.go" && triggerAuditForbiddenInHelper[name] {
						pos := fset.Position(node.Pos())
						violations = append(violations, fmt.Sprintf("%s:%d: %s must not call trigger-mutating store method %s",
							rel, pos.Line, declKey, name))
					}
					if triggerAuditGuardedMutators[name] && isSelectorCall(node.Fun) {
						// Ignore self-calls to HTTP handler methods on Service (e.g. svc.CreateTrigger(w, r, projectID)).
						if !isHTTPTriggerHandlerCall(node) {
							mutatorCalls = append(mutatorCalls, name)
						}
					}
				case *ast.CompositeLit:
					if rel != "pkg/hub/triggerhandlers/trigger_audit.go" && isMutationAuditRecordLit(node) {
						if kind, found := auditRecordAuthoringKind(node); found {
							pos := fset.Position(node.Pos())
							violations = append(violations, fmt.Sprintf("%s:%d: %s constructs MutationAuditRecord with authoring kind %q outside WriteTriggerAuthoringAudit",
								rel, pos.Line, declKey, kind))
						}
					}
				}
				return true
			})

			if len(mutatorCalls) == 0 {
				continue
			}
			if allowList[declKey] {
				usedAllow[declKey] = true
				continue
			}
			if hasAuditHelperCall {
				observedAudited[declKey] = true
				continue
			}
			violations = append(violations, fmt.Sprintf("%s calls %s without calling WriteTriggerAuthoringAudit",
				declKey, strings.Join(triggerAuditUniqueSorted(mutatorCalls), ", ")))
		}
		return nil
	})
	if walkErr != nil {
		return nil, observedAudited, filesScanned, walkErr
	}

	if checkStale {
		for key := range allowList {
			if !usedAllow[key] {
				violations = append(violations, fmt.Sprintf("stale allow-list entry %s did not match any guarded trigger write", key))
			}
		}
	}
	return violations, observedAudited, filesScanned, nil
}

func triggerAuditDeclKey(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return "(" + triggerAuditExprString(fn.Recv.List[0].Type) + ")." + fn.Name.Name
}

func triggerAuditExprString(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return "*" + triggerAuditExprString(e.X)
	case *ast.SelectorExpr:
		return triggerAuditExprString(e.X) + "." + e.Sel.Name
	case *ast.IndexExpr:
		return triggerAuditExprString(e.X)
	default:
		return fmt.Sprintf("%T", expr)
	}
}

func triggerAuditCalleeName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	default:
		return ""
	}
}

func isSelectorCall(fun ast.Expr) bool {
	_, ok := fun.(*ast.SelectorExpr)
	return ok
}

// isHTTPTriggerHandlerCall distinguishes HTTP route dispatch calls
// (svc.CreateTrigger(w, r, projectID) / svc.UpdateTrigger(w, r, projectID, id))
// from store.TriggerStore calls (tx.CreateTrigger(ctx, tr) /
// tx.UpdateTrigger(ctx, tr, fields, expectedRevision, attr)).
func isHTTPTriggerHandlerCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch sel.Sel.Name {
	case "CreateTrigger":
		// store.TriggerStore.CreateTrigger takes 2 args (ctx, tr);
		// Service.CreateTrigger takes 3 args (w, r, projectID).
		return len(call.Args) == 3
	case "UpdateTrigger":
		// store.TriggerStore.UpdateTrigger takes 5 args (ctx, tr, fields, rev, attr);
		// Service.UpdateTrigger takes 4 args (w, r, projectID, triggerID).
		return len(call.Args) == 4
	default:
		return false
	}
}

func isMutationAuditRecordLit(lit *ast.CompositeLit) bool {
	switch t := lit.Type.(type) {
	case *ast.Ident:
		return t.Name == "MutationAuditRecord"
	case *ast.SelectorExpr:
		return t.Sel.Name == "MutationAuditRecord"
	default:
		return false
	}
}

func auditRecordAuthoringKind(lit *ast.CompositeLit) (string, bool) {
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != "MutationType" {
			continue
		}
		switch v := kv.Value.(type) {
		case *ast.BasicLit:
			if v.Kind == token.STRING {
				s, err := strconv.Unquote(v.Value)
				if err == nil && triggerAuditKindLiterals[s] {
					return s, true
				}
			}
		case *ast.Ident:
			if triggerAuditKindIdents[v.Name] {
				return v.Name, true
			}
		case *ast.SelectorExpr:
			if triggerAuditKindIdents[v.Sel.Name] {
				return v.Sel.Name, true
			}
		}
	}
	return "", false
}

func triggerAuditWriteSyntheticFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func triggerAuditContainsSubstring(lines []string, sub string) bool {
	for _, l := range lines {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

func triggerAuditUniqueSorted(in []string) []string {
	m := make(map[string]struct{}, len(in))
	for _, s := range in {
		m[s] = struct{}{}
	}
	out := make([]string, 0, len(m))
	for s := range m {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
