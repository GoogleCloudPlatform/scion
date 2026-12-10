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

// Command checktriggerreattribution enforces the §11.6 structural invariant
// over pkg/hub/... (mixed-rule-arrays-design.md §11.6, ptone/scion#9916,
// hardened in ptone/scion#9990): every trigger re-attribution or
// AuthorityCeiling / InitiatorAttribution write outside allow-listed create
// and schedule paths must go through (triggerService).reattributeTriggerRevision.
//
// It type-checks every non-test package under ./pkg/hub/... that is pkg/hub
// or transitively imports pkg/store using go/packages + go/types. Because
// type-checking pkg/hub compiles export data for pkg/hub and its dependency
// closure, this checker runs as a standalone CI step and via `make ci-full`
// (hack/check-trigger-reattribution.sh) rather than inside a pkg/hub shard
// test binary.
//
// Checked shapes:
//  1. Any reference to a shape-1 re-attribution target (hub.reattributeInitiator,
//     scheduler.Deps.ReattributeInitiator, or hub.triggerServiceDeps.ReattributeInitiator —
//     direct call, local function or method value alias, method expression, or
//     package-level var/func-literal alias) resolved via go/types outside
//     reattribAllowed (explicit file + receiver+func table).
//  2. Any direct assignment, increment/decrement, copy destination, or
//     address-of targeting store.Trigger's .AuthorityCeiling or
//     .InitiatorAttribution — including promoted writes through the embedded
//     InitiatorAttribution (e.g. tr.AuthorizationRevision++,
//     tr.InitiatorPrincipalID = ...) and sub-field/index writes
//     (e.g. tr.AuthorityCeiling.Kind = ..., &tr.AuthorityCeiling.PermissionIDs) —
//     resolved via go/types info.Selections (so unrelated structs with
//     same-named fields are not flagged) in any top-level declaration
//     (FuncDecl or package-level GenDecl/FuncLit) outside reattribAllowed.
//     Known limit (O6): mutating AuthorityCeiling.PermissionIDs indirectly
//     through a copied slice header variable (e.g. ids := tr.AuthorityCeiling.PermissionIDs;
//     ids[0] = "admin") is not tracked by this single-pass AST/type checker.
//  3. Any composite literal whose resolved type is store.Trigger (including
//     type aliases and defined types sharing its underlying struct) setting
//     AuthorityCeiling outside triggerCeilingLiteralAllowed (explicit
//     create-path methods only).
//  4. Sink check (type/signature-based via types.Identical, including generic
//     function-typed type parameters):
//     a. Any non-call selection whose type matches the UpdateTrigger sink
//     signature (catching method values `up := ts.UpdateTrigger` and method
//     expressions `me := store.TriggerStore.UpdateTrigger`).
//     b. Any call expression (direct, method value, function variable, method
//     expression, or generic function-typed type parameter) whose callee
//     signature matches the UpdateTrigger sink and whose last argument is not
//     untyped nil, unless the enclosing declaration is in
//     triggerUpdateWithAttrAllowed AND calls
//     (triggerService).reattributeTriggerRevision.
//  5. Stale allow-list check (when scanning ./pkg/hub/...): every allow-listed
//     (file, receiver+func) entry across all three tables must actually match
//     a guarded shape in the tree.
//
// Exit codes: 0 no finding, 1 findings, 2 could not analyse (load/type errors
// or empty package selection).
package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

const (
	hubPkgPath             = "github.com/GoogleCloudPlatform/scion/pkg/hub"
	schedulerPkgPath       = "github.com/GoogleCloudPlatform/scion/pkg/hub/scheduler"
	triggerHandlersPkgPath = "github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	storePkgPath           = "github.com/GoogleCloudPlatform/scion/pkg/store"

	// hubStoreFakesPkgPath is excluded from the trigger re-attribution scan by
	// exact import path only: it is a testsupport-only store wrapper package
	// declared `testsupport internal/hubstorefakes` in hack/areadag/dag.txt, so
	// production imports are forbidden by check-areadag (mirroring
	// hack/check-conversation-upsert-guard.sh). verifyExcludedTestSupportInAreaDAG
	// reads hack/areadag/dag.txt at runtime so promoting the package out of
	// testsupport immediately fails the guard.
	hubStoreFakesPkgPath = "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	hubStoreFakesDAGRel  = "internal/hubstorefakes"
)

func isExcludedTestSupportPkg(pkgPath string) bool {
	return pkgPath == hubStoreFakesPkgPath
}

// verifyExcludedTestSupportInAreaDAG confirms that hack/areadag/dag.txt still
// declares internal/hubstorefakes as testsupport. If the package is ever
// promoted to a production area/leaf or removed from testsupport, the guard
// fails closed rather than silently skipping a production package.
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
	return fmt.Errorf("%s is not declared as 'testsupport %s' in %s; remove the hubstorefakes exclusion or restore its testsupport declaration", hubStoreFakesPkgPath, hubStoreFakesDAGRel, dagPath)
}

type triggerReattributionAllowLists struct {
	// reattribAllowed lists (relPath -> declKey) permitted to reference
	// reattributeInitiator or write/take-address-of .AuthorityCeiling or
	// .InitiatorAttribution (and their sub-fields). Method keys include the
	// receiver type (e.g. "(*Server).updateSchedule").
	reattribAllowed map[string]map[string]bool
	// triggerCeilingLiteralAllowed lists (relPath -> declKey) permitted to
	// construct store.Trigger{..., AuthorityCeiling: ...} creation literals.
	triggerCeilingLiteralAllowed map[string]map[string]bool
	// triggerUpdateWithAttrAllowed lists (relPath -> declKey) permitted to
	// call UpdateTrigger(..., nonNilAttr), provided the function also calls
	// triggerhandlers.(Service).ReattributeTriggerRevision.
	triggerUpdateWithAttrAllowed map[string]map[string]bool
}

func defaultTriggerReattributionAllowLists() triggerReattributionAllowLists {
	return triggerReattributionAllowLists{
		reattribAllowed: map[string]map[string]bool{
			"triggerhandlers/trigger_rules.go": {"(Service).ReattributeTriggerRevision": true},
			"deps_triggers.go":                 {"(triggerDeps).ReattributeInitiator": true},
			"scheduler/handlers_schedules.go":  {"(Service).UpdateSchedule": true, "(Service).ResumeSchedule": true},
			"deps_scheduler.go":                {"(schedulerDeps).ReattributeInitiator": true},
		},
		triggerCeilingLiteralAllowed: map[string]map[string]bool{
			"triggerhandlers/handlers_triggers.go": {"(Service).CreateTriggerCore": true},
			"handlers_webhook_endpoints.go":        {"(*Server).createWebhookEndpoint": true},
		},
		triggerUpdateWithAttrAllowed: map[string]map[string]bool{
			"triggerhandlers/handlers_triggers.go": {"(Service).UpdateTriggerCore": true, "(Service).ResumeTriggerCore": true},
		},
	}
}

type targetKind int

const (
	targetKindFunc targetKind = iota
	targetKindMethod
	targetKindIfaceMethod
)

type targetRole int

const (
	targetRoleShape1 targetRole = iota
	targetRoleGuardedHelper
)

type triggerReattributionTargetSpec struct {
	pkgPath  string
	typeName string
	name     string
	kind     targetKind
	role     targetRole
	required bool
}

func (s triggerReattributionTargetSpec) displayName() string {
	if s.typeName == "" {
		return s.name
	}
	return s.typeName + "." + s.name
}

func defaultTriggerReattributionTargetSpecs() []triggerReattributionTargetSpec {
	return []triggerReattributionTargetSpec{
		{pkgPath: hubPkgPath, typeName: "", name: "reattributeInitiator", kind: targetKindFunc, role: targetRoleShape1, required: true},
		{pkgPath: schedulerPkgPath, typeName: "Deps", name: "ReattributeInitiator", kind: targetKindIfaceMethod, role: targetRoleShape1, required: true},
		{pkgPath: triggerHandlersPkgPath, typeName: "Deps", name: "ReattributeInitiator", kind: targetKindIfaceMethod, role: targetRoleShape1, required: true},
		{pkgPath: triggerHandlersPkgPath, typeName: "Service", name: "ReattributeTriggerRevision", kind: targetKindMethod, role: targetRoleGuardedHelper, required: true},
	}
}

type triggerReattributionTargets struct {
	storeTriggerType      types.Type
	updateTriggerBoundSig *types.Signature
	shape1Targets         map[*types.Func]string
	guardedHelperFunc     *types.Func
}

type checkedTriggerGuardPackage struct {
	fset  *token.FileSet
	pkg   *types.Package
	info  *types.Info
	files map[string]*ast.File
}

func resolveTargetFunc(pkg *types.Package, spec triggerReattributionTargetSpec) *types.Func {
	if pkg == nil {
		return nil
	}
	switch spec.kind {
	case targetKindFunc:
		if obj := pkg.Scope().Lookup(spec.name); obj != nil {
			if fn, ok := obj.(*types.Func); ok {
				return fn
			}
		}
	case targetKindMethod:
		typeObj := pkg.Scope().Lookup(spec.typeName)
		if typeObj == nil {
			return nil
		}
		for _, recvType := range []types.Type{types.NewPointer(typeObj.Type()), typeObj.Type()} {
			mset := types.NewMethodSet(recvType)
			if sel := mset.Lookup(pkg, spec.name); sel != nil {
				if fn, ok := sel.Obj().(*types.Func); ok {
					return fn
				}
			}
		}
	case targetKindIfaceMethod:
		typeObj := pkg.Scope().Lookup(spec.typeName)
		if typeObj == nil {
			return nil
		}
		iface, ok := typeObj.Type().Underlying().(*types.Interface)
		if !ok {
			return nil
		}
		for i := 0; i < iface.NumMethods(); i++ {
			m := iface.Method(i)
			if m.Name() == spec.name {
				return m
			}
		}
	}
	return nil
}

func resolveTriggerReattributionTargets(
	storePkg *types.Package,
	pkgsByPath map[string]*types.Package,
	specs []triggerReattributionTargetSpec,
	requireTargets bool,
) (triggerReattributionTargets, error) {
	if storePkg == nil {
		return triggerReattributionTargets{}, fmt.Errorf("missing store package")
	}
	triggerObj := storePkg.Scope().Lookup("Trigger")
	if triggerObj == nil {
		return triggerReattributionTargets{}, fmt.Errorf("store.Trigger not found")
	}
	triggerStoreObj := storePkg.Scope().Lookup("TriggerStore")
	if triggerStoreObj == nil {
		return triggerReattributionTargets{}, fmt.Errorf("store.TriggerStore not found")
	}
	iface, ok := triggerStoreObj.Type().Underlying().(*types.Interface)
	if !ok {
		return triggerReattributionTargets{}, fmt.Errorf("store.TriggerStore is not an interface")
	}
	var updateSig *types.Signature
	for i := 0; i < iface.NumMethods(); i++ {
		m := iface.Method(i)
		if m.Name() == "UpdateTrigger" {
			sig, ok := m.Type().(*types.Signature)
			if !ok {
				return triggerReattributionTargets{}, fmt.Errorf("store.TriggerStore.UpdateTrigger is not a signature")
			}
			updateSig = stripSignatureRecv(sig)
			break
		}
	}
	if updateSig == nil {
		return triggerReattributionTargets{}, fmt.Errorf("store.TriggerStore.UpdateTrigger not found")
	}

	targets := triggerReattributionTargets{
		storeTriggerType:      triggerObj.Type(),
		updateTriggerBoundSig: updateSig,
		shape1Targets:         make(map[*types.Func]string),
	}

	for _, spec := range specs {
		pkg := pkgsByPath[spec.pkgPath]
		fn := resolveTargetFunc(pkg, spec)
		if fn == nil {
			if spec.required && requireTargets {
				return triggerReattributionTargets{}, fmt.Errorf("required target %s in %s not found", spec.displayName(), spec.pkgPath)
			}
			continue
		}
		switch spec.role {
		case targetRoleShape1:
			targets.shape1Targets[fn] = spec.displayName()
		case targetRoleGuardedHelper:
			targets.guardedHelperFunc = fn
		}
	}

	return targets, nil
}

func isAllowedEntry(table map[string]map[string]bool, file, declKey string) bool {
	if decls, ok := table[file]; ok {
		return decls[declKey]
	}
	return false
}

func markSeenEntry(seen map[string]map[string]bool, file, declKey string) {
	if seen[file] == nil {
		seen[file] = make(map[string]bool)
	}
	seen[file][declKey] = true
}

func stripSignatureRecv(sig *types.Signature) *types.Signature {
	if sig.Recv() == nil {
		return sig
	}
	return types.NewSignatureType(nil, nil, nil, sig.Params(), sig.Results(), sig.Variadic())
}

func isStoreTriggerType(t, storeTriggerType types.Type) bool {
	if t == nil || storeTriggerType == nil {
		return false
	}
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	// types.Identical sees through type aliases (`type T = store.Trigger`);
	// comparing Underlying() also catches defined types (`type T store.Trigger`).
	if types.Identical(t, storeTriggerType) {
		return true
	}
	return types.Identical(t.Underlying(), storeTriggerType.Underlying())
}

func sigMatchesUpdateTrigger(t types.Type, boundSig *types.Signature) bool {
	if t == nil || boundSig == nil {
		return false
	}
	t = types.Unalias(t)
	if tp, ok := t.(*types.TypeParam); ok {
		return constraintMatchesUpdateTrigger(tp.Constraint(), boundSig, map[types.Type]bool{})
	}
	sig, ok := t.Underlying().(*types.Signature)
	if !ok {
		return false
	}
	if types.Identical(stripSignatureRecv(sig), boundSig) {
		return true
	}
	// Method expression form: func(Recv, ctx, *Trigger, TriggerFieldMask, int, bool, *InitiatorAttribution) error.
	if sig.Variadic() != boundSig.Variadic() {
		return false
	}
	if sig.Params().Len() != boundSig.Params().Len()+1 {
		return false
	}
	if !types.Identical(sig.Results(), boundSig.Results()) {
		return false
	}
	tail := make([]*types.Var, boundSig.Params().Len())
	for i := 0; i < boundSig.Params().Len(); i++ {
		tail[i] = sig.Params().At(i + 1)
	}
	return types.Identical(types.NewTuple(tail...), boundSig.Params())
}

// constraintMatchesUpdateTrigger reports whether any type term in a type
// parameter's constraint interface matches the UpdateTrigger sink signature.
func constraintMatchesUpdateTrigger(constraint types.Type, boundSig *types.Signature, seen map[types.Type]bool) bool {
	if constraint == nil || seen[constraint] {
		return false
	}
	seen[constraint] = true
	switch c := types.Unalias(constraint).Underlying().(type) {
	case *types.Signature:
		return sigMatchesUpdateTrigger(c, boundSig)
	case *types.Union:
		for i := 0; i < c.Len(); i++ {
			if constraintMatchesUpdateTrigger(c.Term(i).Type(), boundSig, seen) {
				return true
			}
		}
	case *types.Interface:
		for i := 0; i < c.NumEmbeddeds(); i++ {
			if constraintMatchesUpdateTrigger(c.EmbeddedType(i), boundSig, seen) {
				return true
			}
		}
	}
	return false
}

func isNilExpr(info *types.Info, expr ast.Expr) bool {
	if expr == nil || info == nil {
		return false
	}
	tv, ok := info.Types[expr]
	return ok && tv.IsNil()
}

func funcDeclKey(fn *ast.FuncDecl, info *types.Info) string {
	if info != nil {
		if fnObj, ok := info.Defs[fn.Name].(*types.Func); ok {
			if sig, ok := fnObj.Type().(*types.Signature); ok && sig.Recv() != nil {
				recvType := types.Unalias(sig.Recv().Type())
				switch rt := recvType.(type) {
				case *types.Pointer:
					if named, ok := types.Unalias(rt.Elem()).(*types.Named); ok {
						return fmt.Sprintf("(*%s).%s", named.Obj().Name(), fn.Name.Name)
					}
				case *types.Named:
					return fmt.Sprintf("(%s).%s", rt.Obj().Name(), fn.Name.Name)
				}
			}
		}
	}
	return fn.Name.Name
}

func valueSpecKey(vs *ast.ValueSpec) string {
	if len(vs.Names) == 0 {
		return "var:<unnamed>"
	}
	names := make([]string, len(vs.Names))
	for i, id := range vs.Names {
		names[i] = id.Name
	}
	return "var:" + strings.Join(names, ",")
}

func funcCallsGuardedHelper(body *ast.BlockStmt, info *types.Info, helperObj *types.Func) bool {
	if body == nil || info == nil || helperObj == nil {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		fun := ast.Unparen(call.Fun)
		switch f := fun.(type) {
		case *ast.SelectorExpr:
			if info.Uses[f.Sel] == helperObj {
				found = true
			}
		case *ast.Ident:
			if info.Uses[f] == helperObj {
				found = true
			}
		}
		return !found
	})
	return found
}

func collectDirectCallSelectors(root ast.Node) map[*ast.SelectorExpr]bool {
	direct := make(map[*ast.SelectorExpr]bool)
	ast.Inspect(root, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
			direct[sel] = true
		}
		return true
	})
	return direct
}

// guardedTriggerFieldSelection checks whether sel selects (directly or via an
// embedded promoted path) the AuthorityCeiling or InitiatorAttribution field
// of store.Trigger. Using go/types info.Selections catches promoted writes
// through store.Trigger's embedded InitiatorAttribution (e.g.
// tr.AuthorizationRevision++) while ignoring unrelated structs that happen to
// declare fields with the same names.
func guardedTriggerFieldSelection(sel *ast.SelectorExpr, info *types.Info, storeTriggerType types.Type) string {
	if info == nil || storeTriggerType == nil {
		return ""
	}
	s := info.Selections[sel]
	if s == nil || s.Kind() != types.FieldVal {
		return ""
	}
	cur := s.Recv()
	for _, idx := range s.Index() {
		cur = types.Unalias(cur)
		if ptr, ok := cur.(*types.Pointer); ok {
			cur = types.Unalias(ptr.Elem())
		}
		st, ok := cur.Underlying().(*types.Struct)
		if !ok || idx < 0 || idx >= st.NumFields() {
			return ""
		}
		field := st.Field(idx)
		if isStoreTriggerType(cur, storeTriggerType) &&
			(field.Name() == "AuthorityCeiling" || field.Name() == "InitiatorAttribution") {
			return field.Name()
		}
		cur = field.Type()
	}
	return ""
}

// guardedFieldRoot walks a writable/addressable expression inward through
// selector, index, and dereference chains and reports whether any link selects
// store.Trigger's AuthorityCeiling or InitiatorAttribution field (directly or
// via promotion). This catches whole-field writes (`tr.AuthorityCeiling = c`),
// promoted embedded writes (`tr.AuthorizationRevision++`,
// `tr.InitiatorPrincipalID = ...`), and sub-field/index mutations
// (`tr.AuthorityCeiling.Kind = ...`, `tr.AuthorityCeiling.PermissionIDs[0] = ...`,
// `&tr.AuthorityCeiling.PermissionIDs`).
func guardedFieldRoot(expr ast.Expr, info *types.Info, storeTriggerType types.Type) (string, *ast.SelectorExpr) {
	cur := expr
	for cur != nil {
		cur = ast.Unparen(cur)
		switch e := cur.(type) {
		case *ast.SelectorExpr:
			if field := guardedTriggerFieldSelection(e, info, storeTriggerType); field != "" {
				return field, e
			}
			cur = e.X
		case *ast.IndexExpr:
			cur = e.X
		case *ast.StarExpr:
			cur = e.X
		default:
			return "", nil
		}
	}
	return "", nil
}

func checkTriggerReattributionPackages(
	pkgs []checkedTriggerGuardPackage,
	targets triggerReattributionTargets,
	allow triggerReattributionAllowLists,
	checkStale bool,
) []string {
	var violations []string
	reattribSeen := make(map[string]map[string]bool)
	literalSeen := make(map[string]map[string]bool)
	sinkSeen := make(map[string]map[string]bool)

	inspectDecl := func(
		fset *token.FileSet,
		info *types.Info,
		relPath, declKey string,
		root ast.Node,
		callsGuardedHelper bool,
	) {
		inReattribAllow := isAllowedEntry(allow.reattribAllowed, relPath, declKey)
		inLiteralAllow := isAllowedEntry(allow.triggerCeilingLiteralAllowed, relPath, declKey)
		inSinkAllow := isAllowedEntry(allow.triggerUpdateWithAttrAllowed, relPath, declKey)
		directCallSels := collectDirectCallSelectors(root)

		ast.Inspect(root, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.Ident:
				if fn, ok := info.Uses[node].(*types.Func); ok {
					if targetName, match := targets.shape1Targets[fn]; match {
						if inReattribAllow {
							markSeenEntry(reattribSeen, relPath, declKey)
						} else {
							pos := fset.Position(node.Pos())
							violations = append(violations, fmt.Sprintf("%s: reference to %s in %s:%s (must use Server.reattributeTriggerRevision)", pos, targetName, relPath, declKey))
						}
					}
				}
			case *ast.AssignStmt:
				for _, lhs := range node.Lhs {
					if field, sel := guardedFieldRoot(lhs, info, targets.storeTriggerType); sel != nil {
						if inReattribAllow {
							markSeenEntry(reattribSeen, relPath, declKey)
						} else {
							pos := fset.Position(sel.Pos())
							violations = append(violations, fmt.Sprintf("%s: write to .%s in %s:%s (must use Server.reattributeTriggerRevision)", pos, field, relPath, declKey))
						}
					}
				}
			case *ast.IncDecStmt:
				if field, sel := guardedFieldRoot(node.X, info, targets.storeTriggerType); sel != nil {
					if inReattribAllow {
						markSeenEntry(reattribSeen, relPath, declKey)
					} else {
						pos := fset.Position(sel.Pos())
						violations = append(violations, fmt.Sprintf("%s: write to .%s in %s:%s (must use Server.reattributeTriggerRevision)", pos, field, relPath, declKey))
					}
				}
			case *ast.UnaryExpr:
				if node.Op == token.AND {
					if field, sel := guardedFieldRoot(node.X, info, targets.storeTriggerType); sel != nil {
						if inReattribAllow {
							markSeenEntry(reattribSeen, relPath, declKey)
						} else {
							pos := fset.Position(node.Pos())
							violations = append(violations, fmt.Sprintf("%s: address-of .%s in %s:%s (pointer alias must not bypass Server.reattributeTriggerRevision)", pos, field, relPath, declKey))
						}
					}
				}
			case *ast.CompositeLit:
				if isStoreTriggerType(info.TypeOf(node), targets.storeTriggerType) {
					for _, elt := range node.Elts {
						kv, ok := elt.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						if keyIdent, ok := kv.Key.(*ast.Ident); ok && keyIdent.Name == "AuthorityCeiling" {
							if inLiteralAllow {
								markSeenEntry(literalSeen, relPath, declKey)
							} else {
								pos := fset.Position(kv.Pos())
								violations = append(violations, fmt.Sprintf("%s: store.Trigger composite literal sets AuthorityCeiling in %s:%s (only allow-listed create paths may set it)", pos, relPath, declKey))
							}
						}
					}
				}
			case *ast.SelectorExpr:
				if !directCallSels[node] && sigMatchesUpdateTrigger(info.TypeOf(node), targets.updateTriggerBoundSig) {
					pos := fset.Position(node.Pos())
					violations = append(violations, fmt.Sprintf("%s: non-call selection of UpdateTrigger sink in %s:%s (method values/expressions must not alias UpdateTrigger)", pos, relPath, declKey))
				}
			case *ast.CallExpr:
				if ident, ok := ast.Unparen(node.Fun).(*ast.Ident); ok && len(node.Args) >= 1 {
					if b, ok := info.Uses[ident].(*types.Builtin); ok && b.Name() == "copy" {
						if field, sel := guardedFieldRoot(node.Args[0], info, targets.storeTriggerType); sel != nil {
							if inReattribAllow {
								markSeenEntry(reattribSeen, relPath, declKey)
							} else {
								pos := fset.Position(sel.Pos())
								violations = append(violations, fmt.Sprintf("%s: copy into .%s in %s:%s (must use Server.reattributeTriggerRevision)", pos, field, relPath, declKey))
							}
						}
					}
				}
				if sigMatchesUpdateTrigger(info.TypeOf(node.Fun), targets.updateTriggerBoundSig) && len(node.Args) > 0 {
					lastArg := node.Args[len(node.Args)-1]
					if !isNilExpr(info, lastArg) {
						if inSinkAllow && callsGuardedHelper {
							markSeenEntry(sinkSeen, relPath, declKey)
						} else {
							pos := fset.Position(node.Pos())
							violations = append(violations, fmt.Sprintf("%s: UpdateTrigger with non-nil attribution in %s:%s without allow-listed Server.reattributeTriggerRevision call", pos, relPath, declKey))
						}
					}
				}
			}
			return true
		})
	}

	for _, cp := range pkgs {
		relPaths := make([]string, 0, len(cp.files))
		for p := range cp.files {
			relPaths = append(relPaths, p)
		}
		sort.Strings(relPaths)

		for _, relPath := range relPaths {
			file := cp.files[relPath]
			for _, decl := range file.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					if d.Body == nil {
						continue
					}
					declKey := funcDeclKey(d, cp.info)
					callsHelper := funcCallsGuardedHelper(d.Body, cp.info, targets.guardedHelperFunc)
					inspectDecl(cp.fset, cp.info, relPath, declKey, d.Body, callsHelper)
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok || len(vs.Values) == 0 {
							continue
						}
						declKey := valueSpecKey(vs)
						inspectDecl(cp.fset, cp.info, relPath, declKey, vs, false)
					}
				}
			}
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
				decls := make([]string, 0, len(table[f]))
				for d := range table[f] {
					decls = append(decls, d)
				}
				sort.Strings(decls)
				for _, d := range decls {
					if !isAllowedEntry(seen, f, d) {
						violations = append(violations, fmt.Sprintf("stale %s allow-list entry %s:%s (function missing or no longer performs guarded operation)", kind, f, d))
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

func importsPackageTransitively(p *packages.Package, wantPkgPath string, seen map[string]bool) bool {
	if p == nil || seen[p.PkgPath] {
		return false
	}
	seen[p.PkgPath] = true
	if p.PkgPath == wantPkgPath {
		return true
	}
	for _, imp := range p.Imports {
		if importsPackageTransitively(imp, wantPkgPath, seen) {
			return true
		}
	}
	return false
}

func selectTargets(list []*packages.Package) []string {
	var targetPatterns []string
	for _, p := range list {
		if isExcludedTestSupportPkg(p.PkgPath) {
			continue
		}
		if p.PkgPath == hubPkgPath || importsPackageTransitively(p, storePkgPath, map[string]bool{}) {
			targetPatterns = append(targetPatterns, p.PkgPath)
		}
	}
	sort.Strings(targetPatterns)
	return targetPatterns
}

// load discovers packages matching patterns under dir and type-checks those
// that are pkg/hub or transitively import pkg/store.
func load(dir, relBaseDir string, specs []triggerReattributionTargetSpec, requireTargets bool, patterns ...string) ([]checkedTriggerGuardPackage, triggerReattributionTargets, error) {
	absBase, err := filepath.Abs(relBaseDir)
	if err != nil {
		return nil, triggerReattributionTargets{}, err
	}

	list, err := packages.Load(&packages.Config{
		Mode: packages.NeedName | packages.NeedImports | packages.NeedDeps,
		Dir:  dir,
	}, patterns...)
	if err != nil {
		return nil, triggerReattributionTargets{}, err
	}
	if n := packages.PrintErrors(list); n > 0 {
		return nil, triggerReattributionTargets{}, fmt.Errorf("%d package discovery error(s)", n)
	}

	targetPatterns := selectTargets(list)
	if len(targetPatterns) == 0 {
		return nil, triggerReattributionTargets{}, nil
	}

	fset := token.NewFileSet()
	loaded, err := packages.Load(&packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports,
		Dir:  dir,
		Fset: fset,
	}, targetPatterns...)
	if err != nil {
		return nil, triggerReattributionTargets{}, err
	}
	if n := packages.PrintErrors(loaded); n > 0 {
		return nil, triggerReattributionTargets{}, fmt.Errorf("%d package type-check error(s)", n)
	}

	var storePkg *types.Package
	pkgsByPath := make(map[string]*types.Package, len(loaded))
	checked := make([]checkedTriggerGuardPackage, 0, len(loaded))
	for _, p := range loaded {
		pkgsByPath[p.PkgPath] = p.Types
		for impPath, imp := range p.Imports {
			if _, exists := pkgsByPath[impPath]; !exists && imp.Types != nil {
				pkgsByPath[impPath] = imp.Types
			}
		}
		if storePkg == nil {
			if sp, ok := p.Imports[storePkgPath]; ok {
				storePkg = sp.Types
			}
		}
		files := make(map[string]*ast.File, len(p.Syntax))
		for _, f := range p.Syntax {
			tf := fset.File(f.Pos())
			if tf == nil {
				continue
			}
			rel, relErr := filepath.Rel(absBase, tf.Name())
			if relErr != nil {
				return nil, triggerReattributionTargets{}, relErr
			}
			files[filepath.ToSlash(rel)] = f
		}
		checked = append(checked, checkedTriggerGuardPackage{
			fset:  fset,
			pkg:   p.Types,
			info:  p.TypesInfo,
			files: files,
		})
	}

	if storePkg == nil {
		return nil, triggerReattributionTargets{}, fmt.Errorf("failed to resolve %s from loaded imports", storePkgPath)
	}

	targets, err := resolveTriggerReattributionTargets(storePkg, pkgsByPath, specs, requireTargets)
	if err != nil {
		return nil, triggerReattributionTargets{}, err
	}

	return checked, targets, nil
}

func main() {
	args := os.Args[1:]
	if len(args) == 1 && args[0] == "--self-test" {
		os.Exit(selfTest(".", os.Stderr))
	}
	os.Exit(run(".", args, os.Stdout, os.Stderr))
}

// run analyses patterns (default ./pkg/hub/...) under dir and returns:
// 0 = clean, 1 = violations found, 2 = could not analyse (including empty selection).
func run(dir string, patterns []string, stdout, stderr io.Writer) int {
	return runWithTargetSpecs(dir, patterns, defaultTriggerReattributionTargetSpecs(), len(patterns) == 0, stdout, stderr)
}

func runWithTargetSpecs(dir string, patterns []string, specs []triggerReattributionTargetSpec, requireTargets bool, stdout, stderr io.Writer) int {
	defaultScan := len(patterns) == 0
	relBase := dir
	if defaultScan {
		dagPath := filepath.Join(dir, "hack", "areadag", "dag.txt")
		if err := verifyExcludedTestSupportInAreaDAG(dagPath); err != nil {
			_, _ = fmt.Fprintf(stderr, "check-trigger-reattribution: %v\n", err)
			return 1
		}
		patterns = []string{"./pkg/hub/..."}
		relBase = filepath.Join(dir, "pkg", "hub")
	}

	pkgs, targets, err := load(dir, relBase, specs, requireTargets, patterns...)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ABORT: check-trigger-reattribution could not analyse: %v\n", err)
		return 2
	}
	if len(pkgs) == 0 {
		_, _ = fmt.Fprintln(stderr, "ABORT: check-trigger-reattribution selected no package importing pkg/store; nothing was analysed")
		return 2
	}

	violations := checkTriggerReattributionPackages(pkgs, targets, defaultTriggerReattributionAllowLists(), defaultScan)
	if len(violations) > 0 {
		for _, v := range violations {
			_, _ = fmt.Fprintln(stderr, v)
		}
		_, _ = fmt.Fprintf(stderr, "check-trigger-reattribution: %d violation(s); trigger re-attribution must go through (*Server).reattributeTriggerRevision (mixed-rule-arrays-design.md §11.6)\n", len(violations))
		return 1
	}

	_, _ = fmt.Fprintf(stdout, "check-trigger-reattribution: %d package(s) checked, no trigger re-attribution violation\n", len(pkgs))
	return 0
}

// selfTest proves from the module root that the real run path catches planted
// violations (exit 1), passes a clean package (exit 0), fails closed on an
// empty selection (exit 2), catches an interface-method shape-1 violation
// (exit 1), and fails closed when a required interface target is missing (exit 2).
func selfTest(dir string, stderr io.Writer) int {
	if got := run(dir, []string{"./hack/checktriggerreattribution/testdata/violates"}, io.Discard, io.Discard); got != 1 {
		_, _ = fmt.Fprintf(stderr, "check-trigger-reattribution self-test: violates package gave exit %d, want 1\n", got)
		return 2
	}
	if got := run(dir, []string{"./hack/checktriggerreattribution/testdata/clean"}, io.Discard, io.Discard); got != 0 {
		_, _ = fmt.Fprintf(stderr, "check-trigger-reattribution self-test: clean package gave exit %d, want 0\n", got)
		return 2
	}
	if got := run(dir, []string{"./hack/checktriggerreattribution"}, io.Discard, io.Discard); got != 2 {
		_, _ = fmt.Fprintf(stderr, "check-trigger-reattribution self-test: empty selection gave exit %d, want 2\n", got)
		return 2
	}

	const violatesPkgPath = "github.com/GoogleCloudPlatform/scion/hack/checktriggerreattribution/testdata/violates"
	var ifaceStderr bytes.Buffer
	ifaceSpecs := []triggerReattributionTargetSpec{
		{pkgPath: violatesPkgPath, typeName: "ReattributeDeps", name: "ReattributeInitiator", kind: targetKindIfaceMethod, role: targetRoleShape1, required: true},
	}
	if got := runWithTargetSpecs(dir, []string{"./hack/checktriggerreattribution/testdata/violates"}, ifaceSpecs, true, io.Discard, &ifaceStderr); got != 1 {
		_, _ = fmt.Fprintf(stderr, "check-trigger-reattribution self-test: iface-method violates package gave exit %d, want 1\n", got)
		return 2
	}
	if !strings.Contains(ifaceStderr.String(), "ReattributeDeps.ReattributeInitiator") || !strings.Contains(ifaceStderr.String(), "ifaceReattribCall") {
		_, _ = fmt.Fprintf(stderr, "check-trigger-reattribution self-test: iface-method violation missing from stderr:\n%s\n", ifaceStderr.String())
		return 2
	}

	missingSpecs := []triggerReattributionTargetSpec{
		{pkgPath: violatesPkgPath, typeName: "ReattributeDeps", name: "MissingReattributeMethod", kind: targetKindIfaceMethod, role: targetRoleShape1, required: true},
	}
	if got := runWithTargetSpecs(dir, []string{"./hack/checktriggerreattribution/testdata/violates"}, missingSpecs, true, io.Discard, io.Discard); got != 2 {
		_, _ = fmt.Fprintf(stderr, "check-trigger-reattribution self-test: missing required iface row gave exit %d, want 2\n", got)
		return 2
	}

	_, _ = fmt.Fprintln(stderr, "check-trigger-reattribution self-test: ok")
	return 0
}
