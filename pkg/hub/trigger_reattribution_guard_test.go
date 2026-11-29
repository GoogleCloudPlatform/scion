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
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type triggerReattributionAllowLists struct {
	// reattribAllowed lists (relPath -> funcName) permitted to reference
	// reattributeInitiator or write/take-address-of .AuthorityCeiling.
	reattribAllowed map[string]map[string]bool
	// triggerCeilingLiteralAllowed lists (relPath -> funcName) permitted to
	// construct store.Trigger{..., AuthorityCeiling: ...} creation literals.
	triggerCeilingLiteralAllowed map[string]map[string]bool
	// triggerUpdateWithAttrAllowed lists (relPath -> funcName) permitted to
	// call UpdateTrigger(..., nonNilAttr), provided the function also calls
	// reattributeTriggerRevision.
	triggerUpdateWithAttrAllowed map[string]map[string]bool
}

func defaultTriggerReattributionAllowLists() triggerReattributionAllowLists {
	return triggerReattributionAllowLists{
		reattribAllowed: map[string]map[string]bool{
			"trigger_rules.go":      {"reattributeTriggerRevision": true},
			"handlers_schedules.go": {"updateSchedule": true, "resumeSchedule": true},
		},
		triggerCeilingLiteralAllowed: map[string]map[string]bool{
			"handlers_triggers.go":          {"createTrigger": true},
			"handlers_webhook_endpoints.go": {"createWebhookEndpoint": true},
		},
		triggerUpdateWithAttrAllowed: map[string]map[string]bool{
			"handlers_triggers.go": {"updateTrigger": true, "resumeTrigger": true},
		},
	}
}

func isAllowedEntry(table map[string]map[string]bool, file, fn string) bool {
	if fns, ok := table[file]; ok {
		return fns[fn]
	}
	return false
}

func markSeenEntry(seen map[string]map[string]bool, file, fn string) {
	if seen[file] == nil {
		seen[file] = make(map[string]bool)
	}
	seen[file][fn] = true
}

func isStoreTriggerType(expr ast.Expr) bool {
	switch t := expr.(type) {
	case *ast.SelectorExpr:
		if pkgIdent, ok := t.X.(*ast.Ident); ok && pkgIdent.Name == "store" && t.Sel.Name == "Trigger" {
			return true
		}
	case *ast.Ident:
		if t.Name == "Trigger" {
			return true
		}
	}
	return false
}

func funcCallsHelper(body *ast.BlockStmt, helperName string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			if fun.Sel.Name == helperName {
				found = true
			}
		case *ast.Ident:
			if fun.Name == helperName {
				found = true
			}
		}
		return !found
	})
	return found
}

// checkTriggerReattributionFiles inspects parsed non-test Go files under
// pkg/hub for any trigger re-attribution or AuthorityCeiling write outside
// Server.reattributeTriggerRevision (mixed-rule-arrays-design.md §11.6,
// ptone/scion#9916).
//
// Checked shapes (R1 + O1):
//  1. Any reference to reattributeInitiator (direct call OR function value alias)
//     outside reattribAllowed (explicit file + function table).
//  2. Any direct assignment to .AuthorityCeiling OR address-of (&x.AuthorityCeiling,
//     preventing pointer-write aliases) outside reattribAllowed.
//  3. Any store.Trigger{..., AuthorityCeiling: ...} composite literal outside
//     triggerCeilingLiteralAllowed (explicit create-path functions only).
//  4. Sink check: any UpdateTrigger(...) call whose last argument is not the
//     literal identifier nil, unless the enclosing function is in
//     triggerUpdateWithAttrAllowed AND calls reattributeTriggerRevision.
//  5. Stale allow-list check (when checkStale is true): every allow-listed
//     (file, func) entry must actually match a guarded shape in the tree.
func checkTriggerReattributionFiles(
	fset *token.FileSet,
	files map[string]*ast.File,
	allow triggerReattributionAllowLists,
	checkStale bool,
) []string {
	var violations []string
	reattribSeen := make(map[string]map[string]bool)
	literalSeen := make(map[string]map[string]bool)
	sinkSeen := make(map[string]map[string]bool)

	relPaths := make([]string, 0, len(files))
	for p := range files {
		relPaths = append(relPaths, p)
	}
	sort.Strings(relPaths)

	for _, relPath := range relPaths {
		file := files[relPath]
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			fnName := fn.Name.Name
			inReattribAllow := isAllowedEntry(allow.reattribAllowed, relPath, fnName)
			inLiteralAllow := isAllowedEntry(allow.triggerCeilingLiteralAllowed, relPath, fnName)
			inSinkAllow := isAllowedEntry(allow.triggerUpdateWithAttrAllowed, relPath, fnName)
			callsGuardedHelper := funcCallsHelper(fn.Body, "reattributeTriggerRevision")

			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.Ident:
					if node.Name == "reattributeInitiator" {
						if inReattribAllow {
							markSeenEntry(reattribSeen, relPath, fnName)
						} else {
							pos := fset.Position(node.Pos())
							violations = append(violations, fmt.Sprintf("%s: reference to reattributeInitiator in %s:%s (must use Server.reattributeTriggerRevision)", pos, relPath, fnName))
						}
					}
				case *ast.AssignStmt:
					for _, lhs := range node.Lhs {
						if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "AuthorityCeiling" {
							if inReattribAllow {
								markSeenEntry(reattribSeen, relPath, fnName)
							} else {
								pos := fset.Position(sel.Pos())
								violations = append(violations, fmt.Sprintf("%s: direct assignment to .AuthorityCeiling in %s:%s (must use Server.reattributeTriggerRevision)", pos, relPath, fnName))
							}
						}
					}
				case *ast.UnaryExpr:
					if node.Op == token.AND {
						if sel, ok := node.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "AuthorityCeiling" {
							if inReattribAllow {
								markSeenEntry(reattribSeen, relPath, fnName)
							} else {
								pos := fset.Position(node.Pos())
								violations = append(violations, fmt.Sprintf("%s: address-of .AuthorityCeiling in %s:%s (pointer alias must not bypass Server.reattributeTriggerRevision)", pos, relPath, fnName))
							}
						}
					}
				case *ast.CompositeLit:
					if isStoreTriggerType(node.Type) {
						for _, elt := range node.Elts {
							kv, ok := elt.(*ast.KeyValueExpr)
							if !ok {
								continue
							}
							if keyIdent, ok := kv.Key.(*ast.Ident); ok && keyIdent.Name == "AuthorityCeiling" {
								if inLiteralAllow {
									markSeenEntry(literalSeen, relPath, fnName)
								} else {
									pos := fset.Position(kv.Pos())
									violations = append(violations, fmt.Sprintf("%s: store.Trigger composite literal sets AuthorityCeiling in %s:%s (only allow-listed create paths may set it)", pos, relPath, fnName))
								}
							}
						}
					}
				case *ast.CallExpr:
					var isUpdateTrigger bool
					if sel, ok := node.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "UpdateTrigger" {
						isUpdateTrigger = true
					}
					if isUpdateTrigger && len(node.Args) > 0 {
						lastArg := node.Args[len(node.Args)-1]
						isNilLit := false
						if ident, ok := lastArg.(*ast.Ident); ok && ident.Name == "nil" {
							isNilLit = true
						}
						if !isNilLit {
							if inSinkAllow && callsGuardedHelper {
								markSeenEntry(sinkSeen, relPath, fnName)
							} else {
								pos := fset.Position(node.Pos())
								violations = append(violations, fmt.Sprintf("%s: UpdateTrigger with non-nil attribution in %s:%s without allow-listed Server.reattributeTriggerRevision call", pos, relPath, fnName))
							}
						}
					}
				}
				return true
			})
		}
	}

	if checkStale {
		checkStaleTable := func(kind string, table, seen map[string]map[string]bool) {
			filesList := make([]string, 0, len(table))
			for f := range table {
				filesList = append(filesList, f)
			}
			sort.Strings(filesList)
			for _, f := range filesList {
				fns := make([]string, 0, len(table[f]))
				for fn := range table[f] {
					fns = append(fns, fn)
				}
				sort.Strings(fns)
				for _, fn := range fns {
					if !isAllowedEntry(seen, f, fn) {
						violations = append(violations, fmt.Sprintf("stale %s allow-list entry %s:%s (function missing or no longer performs guarded operation)", kind, f, fn))
					}
				}
			}
		}
		checkStaleTable("reattribAllowed", allow.reattribAllowed, reattribSeen)
		checkStaleTable("triggerCeilingLiteralAllowed", allow.triggerCeilingLiteralAllowed, literalSeen)
		checkStaleTable("triggerUpdateWithAttrAllowed", allow.triggerUpdateWithAttrAllowed, sinkSeen)
	}

	return violations
}

// TestTriggerReattribution_OnlyViaGuardedHelper enforces the §11.6 structural
// invariant over the real pkg/hub tree (including subpackages): every trigger
// re-attribution site must go through Server.reattributeTriggerRevision, and
// every allow-list entry must stay live (no stale exemptions).
func TestTriggerReattribution_OnlyViaGuardedHelper(t *testing.T) {
	fset := token.NewFileSet()
	files := make(map[string]*ast.File)

	// pkgmove:scan-covers pkg/hub/...
	// Recursively walks all of pkg/hub and every subpackage (skipping only testdata and hidden dot-directories).
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".") && path != "." {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		parsed, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		files[filepath.ToSlash(path)] = parsed
		return nil
	})
	require.NoError(t, err)

	violations := checkTriggerReattributionFiles(fset, files, defaultTriggerReattributionAllowLists(), true)
	require.Empty(t, violations, "trigger re-attribution guard violations:\n%s", strings.Join(violations, "\n"))
}

// TestTriggerReattributionGuard_SelfTests verifies that the AST guard catches
// every planted violation shape from review 3 (R1 + O1: m1, m2, m3a/b/c, stale
// allow-list) and accepts legitimate create-path literals and nil-attr updates.
func TestTriggerReattributionGuard_SelfTests(t *testing.T) {
	parseSources := func(t *testing.T, srcs map[string]string) (*token.FileSet, map[string]*ast.File) {
		t.Helper()
		fset := token.NewFileSet()
		parsed := make(map[string]*ast.File, len(srcs))
		for path, src := range srcs {
			f, err := parser.ParseFile(fset, path, src, 0)
			require.NoError(t, err, "parse planted %s", path)
			parsed[path] = f
		}
		return fset, parsed
	}

	t.Run("R1_m1_trigger_reattribution_inside_handlers_schedules_outside_allowlist", func(t *testing.T) {
		fset, files := parseSources(t, map[string]string{
			"handlers_schedules.go": `package hub
func updateSchedule() {
	schedule.AuthorityCeiling = ceiling
	_ = reattributeInitiator(ctx, schedule.InitiatorAttribution)
}
func sneakyTriggerHelper() {
	tr.AuthorityCeiling = ceiling
	_ = reattributeInitiator(ctx, tr.InitiatorAttribution)
}`,
		})
		violations := checkTriggerReattributionFiles(fset, files, defaultTriggerReattributionAllowLists(), false)
		require.Len(t, violations, 2, "must flag both lines in non-allowlisted function inside handlers_schedules.go: %v", violations)
		assert.Contains(t, violations[0], "handlers_schedules.go:sneakyTriggerHelper")
		assert.Contains(t, violations[1], "handlers_schedules.go:sneakyTriggerHelper")
	})

	t.Run("O1_m2_function_value_alias_of_reattributeInitiator", func(t *testing.T) {
		fset, files := parseSources(t, map[string]string{
			"handlers_triggers.go": `package hub
func aliasedReattrib() {
	f := reattributeInitiator
	_ = f(ctx, tr.InitiatorAttribution)
}`,
		})
		violations := checkTriggerReattributionFiles(fset, files, defaultTriggerReattributionAllowLists(), false)
		require.NotEmpty(t, violations, "must catch function-value alias of reattributeInitiator")
		assert.Contains(t, violations[0], "reattributeInitiator")
	})

	t.Run("O1_m3a_pointer_write_to_AuthorityCeiling", func(t *testing.T) {
		fset, files := parseSources(t, map[string]string{
			"handlers_triggers.go": `package hub
func pointerCeilingWrite() {
	p := &tr.AuthorityCeiling
	*p = ceiling
}`,
		})
		violations := checkTriggerReattributionFiles(fset, files, defaultTriggerReattributionAllowLists(), false)
		require.NotEmpty(t, violations, "must catch address-of .AuthorityCeiling pointer alias")
		assert.Contains(t, violations[0], "address-of .AuthorityCeiling")
	})

	t.Run("O1_m3b_composite_literal_AuthorityCeiling_on_existing_trigger", func(t *testing.T) {
		fset, files := parseSources(t, map[string]string{
			"handlers_triggers.go": `package hub
func overwriteTriggerStruct() {
	*tr = store.Trigger{ID: tr.ID, AuthorityCeiling: ceiling}
}`,
		})
		violations := checkTriggerReattributionFiles(fset, files, defaultTriggerReattributionAllowLists(), false)
		require.NotEmpty(t, violations, "must catch store.Trigger composite literal setting AuthorityCeiling outside create paths")
		assert.Contains(t, violations[0], "composite literal sets AuthorityCeiling")
	})

	t.Run("O1_m3c_manual_attribution_and_UpdateTrigger_sink", func(t *testing.T) {
		fset, files := parseSources(t, map[string]string{
			"handlers_triggers.go": `package hub
func manualReattribSink() {
	a := newInitiatorAttribution(ctx)
	a.AuthorizationRevision = prev + 1
	_ = tx.UpdateTrigger(ctx, tr, fields, prev, true, &a)
}`,
		})
		violations := checkTriggerReattributionFiles(fset, files, defaultTriggerReattributionAllowLists(), false)
		require.NotEmpty(t, violations, "must catch UpdateTrigger with non-nil attribution without reattributeTriggerRevision")
		assert.Contains(t, violations[0], "UpdateTrigger with non-nil attribution")
	})

	t.Run("O1_sink_in_subpackage_caught", func(t *testing.T) {
		fset, files := parseSources(t, map[string]string{
			"trigger/sneaky.go": `package trigger
func subpkgSink() {
	_ = s.UpdateTrigger(ctx, tr, fields, prev, true, &attr)
}`,
		})
		violations := checkTriggerReattributionFiles(fset, files, defaultTriggerReattributionAllowLists(), false)
		require.NotEmpty(t, violations, "must catch UpdateTrigger with non-nil attribution in subpackage")
		assert.Contains(t, violations[0], "trigger/sneaky.go:subpkgSink")
	})

	t.Run("R1_stale_allowlist_entry_fails", func(t *testing.T) {
		fset, files := parseSources(t, map[string]string{
			"handlers_schedules.go": `package hub
func updateSchedule() {
	// no longer re-attributes
}`,
		})
		violations := checkTriggerReattributionFiles(fset, files, defaultTriggerReattributionAllowLists(), true)
		require.NotEmpty(t, violations, "must fail when allow-list entries are missing or no longer re-attribute")
		joined := strings.Join(violations, "\n")
		assert.Contains(t, joined, "stale reattribAllowed allow-list entry handlers_schedules.go:updateSchedule")
		assert.Contains(t, joined, "stale reattribAllowed allow-list entry handlers_schedules.go:resumeSchedule")
	})

	t.Run("positive_controls_create_literals_and_nil_UpdateTrigger_allowed", func(t *testing.T) {
		fset, files := parseSources(t, map[string]string{
			"handlers_triggers.go": `package hub
func createTrigger() {
	_ = &store.Trigger{ID: id, AuthorityCeiling: ceiling}
}
func updateTrigger() {
	attr, _ := s.reattributeTriggerRevision(w, ctx, projectID, tr, rules, ceiling)
	_ = tx.UpdateTrigger(ctx, tr, fields, prev, true, &attr)
}`,
			"schedule_creator_pause.go": `package hub
func pauseTriggerWithReason() {
	_ = ts.UpdateTrigger(ctx, &tr, fields, prev, true, nil)
}`,
		})
		violations := checkTriggerReattributionFiles(fset, files, defaultTriggerReattributionAllowLists(), false)
		assert.Empty(t, violations, "legitimate create literal, guarded updateTrigger, and nil-attr UpdateTrigger must pass")
	})
}
